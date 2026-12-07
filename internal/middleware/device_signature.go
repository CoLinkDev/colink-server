package middleware

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"colink-server/internal/model"
	"colink-server/internal/pkg"
)

const (
	ContextDeviceIDKey = "signedDeviceId"
	signatureDomain    = "colink-device-request-v1"
	timestampWindow    = 300 * time.Second
	nonceRetention     = 600 * time.Second
)

var (
	decimalTimestampPattern = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)
	noncePattern            = regexp.MustCompile(`^[A-Za-z0-9_-]{22}$`)
	keyIDPattern            = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	signaturePattern        = regexp.MustCompile(`^[A-Za-z0-9_-]{86}$`)
)

type DeviceSignatureMiddleware struct {
	db  *gorm.DB
	now func() time.Time
}

func NewDeviceSignatureMiddleware(db *gorm.DB) *DeviceSignatureMiddleware {
	return &DeviceSignatureMiddleware{db: db, now: time.Now}
}

func (m *DeviceSignatureMiddleware) SetClock(now func() time.Time) {
	if now != nil {
		m.now = now
	}
}

func (m *DeviceSignatureMiddleware) Require() gin.HandlerFunc {
	return func(c *gin.Context) {
		deviceID, err := m.verify(c)
		if err != nil {
			writeSignatureError(c, err)
			c.Abort()
			return
		}
		c.Set(ContextDeviceIDKey, deviceID.String())
		c.Next()
	}
}

func (m *DeviceSignatureMiddleware) verify(c *gin.Context) (uuid.UUID, error) {
	deviceValue, timestampValue, nonceValue, keyID, signatureValue, err := signatureHeaders(c.Request)
	if err != nil {
		return uuid.Nil, invalidSignature()
	}
	deviceID, err := uuid.Parse(deviceValue)
	if err != nil || deviceID.Version() != 4 || deviceID.String() != deviceValue {
		return uuid.Nil, invalidSignature()
	}
	timestampMS, err := strconv.ParseInt(timestampValue, 10, 64)
	if err != nil {
		return uuid.Nil, invalidSignature()
	}
	nonce, err := base64.RawURLEncoding.DecodeString(nonceValue)
	if err != nil || len(nonce) != 16 {
		return uuid.Nil, invalidSignature()
	}
	signature, err := base64.RawURLEncoding.DecodeString(signatureValue)
	if err != nil || len(signature) != ed25519.SignatureSize {
		return uuid.Nil, invalidSignature()
	}
	accountValue, ok := c.Get(ContextUserIDKey)
	accountID, err := uuid.Parse(fmt.Sprint(accountValue))
	if !ok || err != nil {
		return uuid.Nil, pkg.InternalError(fmt.Errorf("missing authenticated account"))
	}
	accountCanonical := accountID.String()

	var device model.Device
	if err := m.db.Where("id = ? AND user_id = ?", deviceID, accountID).First(&device).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return uuid.Nil, pkg.NewAppError(http.StatusNotFound, pkg.CodeDeviceNotFound, "device not found")
		}
		return uuid.Nil, pkg.InternalError(err)
	}

	now := m.now().UTC()
	nowMS := now.UnixMilli()
	if !timestampWithinWindow(timestampMS, nowMS) {
		return uuid.Nil, timestampOutOfRange(nowMS)
	}

	publicKeyBytes, err := decodeRegisteredPublicKey(device.PublicKey)
	if err != nil || len(publicKeyBytes) != ed25519.PublicKeySize {
		return uuid.Nil, keyOutOfSync()
	}
	fingerprint := sha256.Sum256(publicKeyBytes)
	expectedKeyID := "sha256:" + hex.EncodeToString(fingerprint[:])
	if keyID != expectedKeyID {
		return uuid.Nil, keyOutOfSync()
	}

	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		return uuid.Nil, invalidSignature()
	}
	c.Request.Body = io.NopCloser(bytes.NewReader(body))
	c.Request.ContentLength = int64(len(body))
	target, ok := rawAPITarget(c.Request.RequestURI)
	if !ok {
		return uuid.Nil, invalidSignature()
	}
	bodyHash := sha256.Sum256(body)
	input := signingInput(c.Request.Method, target, accountCanonical, deviceValue, timestampValue, nonceValue, keyID, hex.EncodeToString(bodyHash[:]))
	if c.Request.Method == "" || c.Request.Method != strings.ToUpper(c.Request.Method) ||
		!ed25519.Verify(ed25519.PublicKey(publicKeyBytes), input, signature) {
		return uuid.Nil, invalidSignature()
	}

	record := model.DeviceRequestNonce{DeviceID: deviceID, Nonce: nonce, ExpiresAt: now.Add(nonceRetention), CreatedAt: now}
	result := m.db.Clauses(clause.OnConflict{DoNothing: true}).Create(&record)
	if result.Error != nil {
		return uuid.Nil, pkg.InternalError(result.Error)
	}
	if result.RowsAffected != 1 {
		return uuid.Nil, invalidSignature()
	}
	return deviceID, nil
}

func signatureHeaders(request *http.Request) (string, string, string, string, string, error) {
	if len(request.Header.Values("Content-Encoding")) != 0 {
		return "", "", "", "", "", fmt.Errorf("content encoding is not allowed")
	}
	values := make([]string, 5)
	for index, name := range []string{"CoLink-Device-Id", "CoLink-Timestamp", "CoLink-Nonce", "CoLink-Key-Id", "CoLink-Signature"} {
		headerValues := request.Header.Values(name)
		if len(headerValues) != 1 {
			return "", "", "", "", "", fmt.Errorf("missing or repeated header")
		}
		values[index] = headerValues[0]
	}
	if !decimalTimestampPattern.MatchString(values[1]) || !noncePattern.MatchString(values[2]) ||
		!keyIDPattern.MatchString(values[3]) || !signaturePattern.MatchString(values[4]) {
		return "", "", "", "", "", fmt.Errorf("malformed header")
	}
	return values[0], values[1], values[2], values[3], values[4], nil
}

func rawAPITarget(requestURI string) (string, bool) {
	index := strings.Index(requestURI, "/api/")
	if index < 0 {
		return "", false
	}
	return requestURI[index:], true
}

func signingInput(method, target, accountID, deviceID, timestamp, nonce, keyID, bodyHash string) []byte {
	return []byte(strings.Join([]string{
		signatureDomain, method, target, accountID, deviceID, timestamp, nonce, keyID, bodyHash,
	}, "\n"))
}

func timestampWithinWindow(timestampMS, serverTimeMS int64) bool {
	windowMS := timestampWindow.Milliseconds()
	return timestampMS >= serverTimeMS-windowMS && timestampMS <= serverTimeMS+windowMS
}

func decodeRegisteredPublicKey(value string) ([]byte, error) {
	return base64.StdEncoding.DecodeString(value)
}

func invalidSignature() *pkg.AppError {
	return pkg.NewAppError(http.StatusBadRequest, pkg.CodeInvalidDeviceSignature, "invalid device signature")
}

func keyOutOfSync() *pkg.AppError {
	return pkg.NewAppError(http.StatusConflict, pkg.CodeDeviceKeyOutOfSync, "device key out of sync")
}

type timestampError struct {
	*pkg.AppError
	serverTimeMS int64
}

func timestampOutOfRange(serverTimeMS int64) error {
	return &timestampError{
		AppError:     pkg.NewAppError(http.StatusBadRequest, pkg.CodeRequestTimestampOutOfRange, "request timestamp out of range"),
		serverTimeMS: serverTimeMS,
	}
}

func writeSignatureError(c *gin.Context, err error) {
	if timestampErr, ok := err.(*timestampError); ok {
		c.JSON(timestampErr.HTTPStatus, gin.H{
			"code": timestampErr.Code, "data": gin.H{"serverTimeMs": timestampErr.serverTimeMS}, "message": timestampErr.Message,
		})
		return
	}
	if appErr, ok := err.(*pkg.AppError); ok {
		c.JSON(appErr.HTTPStatus, gin.H{"code": appErr.Code, "data": nil, "message": appErr.Message})
		return
	}
	c.JSON(http.StatusInternalServerError, gin.H{"code": pkg.CodeInternalError, "data": nil, "message": "internal error"})
}

func SignedDeviceID(c *gin.Context) string {
	value, _ := c.Get(ContextDeviceIDKey)
	deviceID, _ := value.(string)
	return deviceID
}
