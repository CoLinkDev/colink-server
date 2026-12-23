package config

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	defaultUpdateGitHubRepos = "CoLinkDev:colink-android:android,CoLinkDev:colink-desktop:windows,CoLinkDev:colink-desktop:linux,CoLinkDev:colink-desktop:macos"
	defaultNoProxy           = "localhost,127.0.0.1"
)

type Config struct {
	Server   ServerConfig
	Internal InternalConfig
	Device   DeviceConfig
	Database DatabaseConfig
	JWT      JWTConfig
	WS       WSConfig
	Update   UpdateConfig
	Notes    NotesConfig
	Tunnel   TunnelConfig
	Node     NodeConfig
}

type ServerConfig struct {
	Port int
	Mode string
}

type InternalConfig struct {
	Addr      string
	NodeToken string
}

type DeviceConfig struct {
	Limit int
}

type DatabaseConfig struct {
	Host           string
	Port           int
	User           string
	Password       string
	DBName         string
	SSLMode        string
	ConnectTimeout time.Duration
}

type JWTConfig struct {
	Secret     string
	AccessTTL  time.Duration
	RefreshTTL time.Duration
}

type WSConfig struct {
	TicketTTL       time.Duration
	TicketRateLimit int
	MaxMessageBytes int64
}

type UpdateConfig struct {
	CheckInterval time.Duration
	StoragePath   string
	GitHub        GitHubConfig
	Proxy         ProxyConfig
}

type NotesConfig struct {
	LimitBytes          int64
	MaxAttachmentBytes  int64
	MaxMarkdownBytes    int64
	AttachmentRetention time.Duration
	ChangeLogRetention  time.Duration
	StoragePath         string
}

type TunnelConfig struct {
	GeoIPDB               string
	Enabled               bool
	SigningKeys           map[string]ed25519.PrivateKey
	SigningKID            string
	ExchangeWindow        time.Duration
	TicketTTL             time.Duration
	MaxDuration           time.Duration
	IdleTimeout           time.Duration
	MaxBytes              int64
	PairingTimeout        time.Duration
	StallTimeout          time.Duration
	ConcurrentLimit       int
	DailyBytesLimit       int64
	AllocationRateLimit   int
	TicketDeviceRateLimit int
	TicketTunnelRateLimit int
}

type NodeLocation struct {
	Latitude  float64
	Longitude float64
}

type NodeConfig struct {
	PublicURL      string
	CoordinatorURL string
	Token          string
	ListenAddr     string
	DrainGrace     time.Duration
	MaxTunnels     int
	Location       *NodeLocation
}

type ProxyConfig struct {
	HTTP    string
	HTTPS   string
	NoProxy string
}

type GitHubConfig struct {
	Token string
	Repos []GitHubRepoConfig
}

type GitHubRepoConfig struct {
	Owner    string
	Repo     string
	Platform string
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envBool(key string, fallback bool) (bool, error) {
	raw := os.Getenv(key)
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("%s must be a boolean: %q", key, raw)
	}
	return value, nil
}

func envInt(key string, fallback int) (int, error) {
	raw := os.Getenv(key)
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer: %q", key, raw)
	}
	return value, nil
}

func envPositiveInt(key string, fallback int) (int, error) {
	value, err := envInt(key, fallback)
	if err != nil {
		return 0, err
	}
	if value < 1 {
		return 0, fmt.Errorf("%s must be a positive integer", key)
	}
	return value, nil
}

func envNonNegativeInt64(key string, fallback int64) (int64, error) {
	raw := os.Getenv(key)
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || value < 0 {
		return 0, fmt.Errorf("%s must be a non-negative integer", key)
	}
	return value, nil
}

func envPositiveInt64(key string, fallback int64) (int64, error) {
	value, err := envNonNegativeInt64(key, fallback)
	if err != nil || value < 1 {
		if err != nil {
			return 0, err
		}
		return 0, fmt.Errorf("%s must be a positive integer", key)
	}
	return value, nil
}

func envDuration(key string, fallback time.Duration) (time.Duration, error) {
	raw := os.Getenv(key)
	if raw == "" {
		return fallback, nil
	}
	value, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%s must be a duration: %q", key, raw)
	}
	if value <= 0 {
		return 0, fmt.Errorf("%s must be a positive duration", key)
	}
	return value, nil
}

func parseReposEnv(raw string) ([]GitHubRepoConfig, error) {
	var repos []GitHubRepoConfig
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		parts := strings.SplitN(entry, ":", 3)
		if len(parts) != 3 {
			return nil, fmt.Errorf("invalid repo entry %q, expected owner:repo:platform", entry)
		}
		repos = append(repos, GitHubRepoConfig{Owner: parts[0], Repo: parts[1], Platform: parts[2]})
	}
	return repos, nil
}

func parseStringMap(key string, raw string) (map[string]string, error) {
	if strings.TrimSpace(raw) == "" {
		return map[string]string{}, nil
	}
	values := make(map[string]string)
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		return nil, fmt.Errorf("%s must be a JSON object of strings: %w", key, err)
	}
	for name, value := range values {
		if strings.TrimSpace(name) == "" || value == "" {
			return nil, fmt.Errorf("%s must not contain empty names or values", key)
		}
	}
	return values, nil
}

func parsePrivateKeys(key string, raw string) (map[string]ed25519.PrivateKey, error) {
	encoded, err := parseStringMap(key, raw)
	if err != nil {
		return nil, err
	}
	keys := make(map[string]ed25519.PrivateKey, len(encoded))
	for kid, value := range encoded {
		decoded, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return nil, fmt.Errorf("%s[%q] must be base64: %w", key, kid, err)
		}
		switch len(decoded) {
		case ed25519.SeedSize:
			keys[kid] = ed25519.NewKeyFromSeed(decoded)
		case ed25519.PrivateKeySize:
			keys[kid] = ed25519.PrivateKey(decoded)
		default:
			return nil, fmt.Errorf("%s[%q] must contain a 32-byte seed or 64-byte Ed25519 private key", key, kid)
		}
	}
	return keys, nil
}

func parseLocation(key, raw string) (*NodeLocation, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	parts := strings.Split(raw, ",")
	if len(parts) != 2 {
		return nil, fmt.Errorf("%s must be latitude,longitude", key)
	}
	latitude, err := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
	if err != nil || math.IsNaN(latitude) || math.IsInf(latitude, 0) || latitude < -90 || latitude > 90 {
		return nil, fmt.Errorf("%s latitude must be between -90 and 90", key)
	}
	longitude, err := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
	if err != nil || math.IsNaN(longitude) || math.IsInf(longitude, 0) || longitude < -180 || longitude > 180 {
		return nil, fmt.Errorf("%s longitude must be between -180 and 180", key)
	}
	return &NodeLocation{Latitude: latitude, Longitude: longitude}, nil
}

func Load() (*Config, error) {
	var configErrors []error
	collect := func(err error) {
		if err != nil {
			configErrors = append(configErrors, err)
		}
	}

	serverPort, err := envInt("COLINK_SERVER_PORT", 8080)
	collect(err)
	if err == nil && (serverPort < 1 || serverPort > 65535) {
		collect(fmt.Errorf("COLINK_SERVER_PORT must be between 1 and 65535"))
	}
	databasePort, err := envInt("COLINK_DATABASE_PORT", 5432)
	collect(err)
	if err == nil && (databasePort < 1 || databasePort > 65535) {
		collect(fmt.Errorf("COLINK_DATABASE_PORT must be between 1 and 65535"))
	}
	deviceLimit, err := envPositiveInt("COLINK_DEVICE_LIMIT", 20)
	collect(err)
	databaseConnectTimeout, err := envDuration("COLINK_DATABASE_CONNECT_TIMEOUT", 2*time.Minute)
	collect(err)
	accessTTL, accessTTLErr := envDuration("COLINK_JWT_ACCESS_TTL", 72*time.Hour)
	collect(accessTTLErr)
	refreshTTL, refreshTTLErr := envDuration("COLINK_JWT_REFRESH_TTL", 30*24*time.Hour)
	collect(refreshTTLErr)
	if accessTTLErr == nil && refreshTTLErr == nil && accessTTL > refreshTTL {
		collect(fmt.Errorf("COLINK_JWT_ACCESS_TTL must not exceed COLINK_JWT_REFRESH_TTL"))
	}
	ticketTTL, err := envDuration("COLINK_WS_TICKET_TTL", 30*time.Second)
	collect(err)
	ticketRateLimit, err := envPositiveInt("COLINK_WS_TICKET_RATE_LIMIT", 20)
	collect(err)
	maxMessageBytes, err := envPositiveInt64("COLINK_WS_MAX_MESSAGE_BYTES", 8*1024*1024)
	collect(err)
	updateCheckInterval, err := envDuration("COLINK_UPDATE_CHECK_INTERVAL", 30*time.Minute)
	collect(err)
	notesLimitBytes, err := envPositiveInt64("COLINK_NOTES_LIMIT_BYTES", 1024*1024*1024)
	collect(err)
	notesMaxAttachmentBytes, err := envPositiveInt64("COLINK_NOTES_MAX_ATTACHMENT_BYTES", 100*1024*1024)
	collect(err)
	if err == nil && notesMaxAttachmentBytes > notesLimitBytes {
		collect(fmt.Errorf("COLINK_NOTES_MAX_ATTACHMENT_BYTES must not exceed COLINK_NOTES_LIMIT_BYTES"))
	}
	notesMaxMarkdownBytes, err := envPositiveInt64("COLINK_NOTES_MAX_MARKDOWN_BYTES", 2*1024*1024)
	collect(err)
	if err == nil && notesMaxMarkdownBytes > notesLimitBytes {
		collect(fmt.Errorf("COLINK_NOTES_MAX_MARKDOWN_BYTES must not exceed COLINK_NOTES_LIMIT_BYTES"))
	}
	notesAttachmentRetention, err := envDuration("COLINK_NOTES_ATTACHMENT_RETENTION", 7*24*time.Hour)
	collect(err)
	if err == nil && notesAttachmentRetention < 7*24*time.Hour {
		collect(fmt.Errorf("COLINK_NOTES_ATTACHMENT_RETENTION must be at least 168h"))
	}
	notesChangeLogRetention, err := envDuration("COLINK_NOTES_CHANGELOG_RETENTION", 30*24*time.Hour)
	collect(err)

	tunnelEnabled, err := envBool("COLINK_TUNNEL_ENABLED", false)
	collect(err)
	signingKeys, err := parsePrivateKeys("COLINK_TUNNEL_SIGNING_KEYS", os.Getenv("COLINK_TUNNEL_SIGNING_KEYS"))
	collect(err)
	nodeToken := strings.TrimSpace(os.Getenv("COLINK_NODE_TOKEN"))
	exchangeWindow, err := envDuration("COLINK_TUNNEL_EXCHANGE_WINDOW", 120*time.Second)
	collect(err)
	tunnelTicketTTL, err := envDuration("COLINK_TUNNEL_TICKET_TTL", 30*time.Second)
	collect(err)
	maxDuration, err := envDuration("COLINK_TUNNEL_MAX_DURATION", 6*time.Hour)
	collect(err)
	idleTimeout, err := envDuration("COLINK_TUNNEL_IDLE_TIMEOUT", 120*time.Second)
	collect(err)
	maxBytes, err := envNonNegativeInt64("COLINK_TUNNEL_MAX_BYTES", 0)
	collect(err)
	pairingTimeout, err := envDuration("COLINK_TUNNEL_PAIRING_TIMEOUT", 30*time.Second)
	collect(err)
	stallTimeout, err := envDuration("COLINK_TUNNEL_STALL_TIMEOUT", 60*time.Second)
	collect(err)
	concurrentLimit, err := envPositiveInt("COLINK_TUNNEL_ACCOUNT_CONCURRENT_LIMIT", 10)
	collect(err)
	dailyBytesLimit, err := envNonNegativeInt64("COLINK_TUNNEL_ACCOUNT_DAILY_BYTES", 0)
	collect(err)
	allocationRateLimit, err := envPositiveInt("COLINK_TUNNEL_ALLOCATION_RATE_LIMIT", 30)
	collect(err)
	ticketDeviceRateLimit, err := envPositiveInt("COLINK_TUNNEL_TICKET_DEVICE_RATE_LIMIT", 60)
	collect(err)
	ticketTunnelRateLimit, err := envPositiveInt("COLINK_TUNNEL_TICKET_TUNNEL_RATE_LIMIT", 60)
	collect(err)
	drainGrace, err := envDuration("COLINK_NODE_DRAIN_GRACE", 10*time.Minute)
	collect(err)
	nodeMaxTunnels, err := envPositiveInt("COLINK_NODE_MAX_TUNNELS", 1000)
	collect(err)
	nodeLocation, err := parseLocation("COLINK_NODE_LOCATION", os.Getenv("COLINK_NODE_LOCATION"))
	collect(err)

	repos, err := parseReposEnv(env("COLINK_UPDATE_GITHUB_REPOS", defaultUpdateGitHubRepos))
	if err != nil {
		collect(fmt.Errorf("parse COLINK_UPDATE_GITHUB_REPOS: %w", err))
	}

	signingKID := strings.TrimSpace(os.Getenv("COLINK_TUNNEL_SIGNING_KID"))
	if tunnelEnabled {
		if signingKID == "" {
			collect(fmt.Errorf("COLINK_TUNNEL_SIGNING_KID is required when tunnels are enabled"))
		} else if _, ok := signingKeys[signingKID]; !ok {
			collect(fmt.Errorf("COLINK_TUNNEL_SIGNING_KID must name a key in COLINK_TUNNEL_SIGNING_KEYS"))
		}
		if strings.TrimSpace(nodeToken) == "" {
			collect(fmt.Errorf("COLINK_NODE_TOKEN is required when tunnels are enabled"))
		}
	}

	for name, duration := range map[string]time.Duration{
		"COLINK_TUNNEL_MAX_DURATION": maxDuration, "COLINK_TUNNEL_IDLE_TIMEOUT": idleTimeout,
		"COLINK_TUNNEL_PAIRING_TIMEOUT": pairingTimeout, "COLINK_TUNNEL_STALL_TIMEOUT": stallTimeout,
		"COLINK_TUNNEL_TICKET_TTL": tunnelTicketTTL,
	} {
		if duration < time.Second || duration%time.Second != 0 {
			collect(fmt.Errorf("%s must be whole seconds", name))
		}
	}
	if len(configErrors) > 0 {
		return nil, errors.Join(configErrors...)
	}

	return &Config{
		Server: ServerConfig{Port: serverPort, Mode: env("COLINK_SERVER_MODE", "debug")},
		Internal: InternalConfig{
			Addr:      env("COLINK_INTERNAL_API_ADDR", ":8082"),
			NodeToken: nodeToken,
		},
		Device: DeviceConfig{Limit: deviceLimit},
		Database: DatabaseConfig{
			Host: env("COLINK_DATABASE_HOST", "localhost"), Port: databasePort,
			User: env("COLINK_DATABASE_USER", "colink"), Password: env("COLINK_DATABASE_PASSWORD", ""),
			DBName: env("COLINK_DATABASE_DBNAME", "colink"), SSLMode: env("COLINK_DATABASE_SSLMODE", "disable"),
			ConnectTimeout: databaseConnectTimeout,
		},
		JWT: JWTConfig{Secret: env("COLINK_JWT_SECRET", ""), AccessTTL: accessTTL, RefreshTTL: refreshTTL},
		WS:  WSConfig{TicketTTL: ticketTTL, TicketRateLimit: ticketRateLimit, MaxMessageBytes: maxMessageBytes},
		Update: UpdateConfig{
			CheckInterval: updateCheckInterval, StoragePath: env("COLINK_UPDATE_STORAGE_PATH", "./data/updates"),
			GitHub: GitHubConfig{Token: env("COLINK_UPDATE_GITHUB_TOKEN", ""), Repos: repos},
			Proxy:  ProxyConfig{HTTP: env("COLINK_HTTP_PROXY", ""), HTTPS: env("COLINK_HTTPS_PROXY", ""), NoProxy: env("COLINK_NO_PROXY", defaultNoProxy)},
		},
		Notes: NotesConfig{
			LimitBytes: notesLimitBytes, MaxAttachmentBytes: notesMaxAttachmentBytes, MaxMarkdownBytes: notesMaxMarkdownBytes,
			AttachmentRetention: notesAttachmentRetention, ChangeLogRetention: notesChangeLogRetention,
			StoragePath: env("COLINK_NOTES_STORAGE_PATH", "./data/notes"),
		},
		Tunnel: TunnelConfig{
			GeoIPDB: env("COLINK_TUNNEL_GEOIP_DB", ""),
			Enabled: tunnelEnabled, SigningKeys: signingKeys, SigningKID: signingKID,
			ExchangeWindow: exchangeWindow, TicketTTL: tunnelTicketTTL,
			MaxDuration: maxDuration, IdleTimeout: idleTimeout,
			MaxBytes: maxBytes, PairingTimeout: pairingTimeout, StallTimeout: stallTimeout,
			ConcurrentLimit: concurrentLimit, DailyBytesLimit: dailyBytesLimit, AllocationRateLimit: allocationRateLimit,
			TicketDeviceRateLimit: ticketDeviceRateLimit, TicketTunnelRateLimit: ticketTunnelRateLimit,
		},
		Node: NodeConfig{
			PublicURL: env("COLINK_NODE_PUBLIC_URL", ""), CoordinatorURL: env("COLINK_NODE_COORDINATOR_URL", ""),
			Token: nodeToken, ListenAddr: env("COLINK_NODE_LISTEN_ADDR", ":8090"), DrainGrace: drainGrace,
			MaxTunnels: nodeMaxTunnels, Location: nodeLocation,
		},
	}, nil
}

func (c *Config) ValidateTunnelNode() error {
	var validationErrors []error
	if strings.TrimSpace(c.Node.Token) == "" {
		validationErrors = append(validationErrors, fmt.Errorf("COLINK_NODE_TOKEN is required"))
	}
	for key, value := range map[string]string{
		"COLINK_NODE_PUBLIC_URL":      c.Node.PublicURL,
		"COLINK_NODE_COORDINATOR_URL": c.Node.CoordinatorURL,
	} {
		parsed, err := url.Parse(value)
		if err != nil || parsed.Scheme == "" || parsed.Host == "" {
			validationErrors = append(validationErrors, fmt.Errorf("%s must be an absolute URL", key))
		}
	}
	publicURL, _ := url.Parse(c.Node.PublicURL)
	if publicURL != nil {
		publicURL.Scheme = strings.ToLower(publicURL.Scheme)
	}
	if publicURL != nil && publicURL.Scheme != "ws" && publicURL.Scheme != "wss" {
		validationErrors = append(validationErrors, fmt.Errorf("COLINK_NODE_PUBLIC_URL must use ws or wss"))
	}
	if publicURL != nil && (publicURL.User != nil || publicURL.RawQuery != "" || publicURL.Fragment != "" || publicURL.Opaque != "" || publicURL.RawPath != "") {
		validationErrors = append(validationErrors, fmt.Errorf("COLINK_NODE_PUBLIC_URL must not contain credentials, query, fragment or an encoded path"))
	}
	if c.Node.MaxTunnels <= 0 {
		validationErrors = append(validationErrors, fmt.Errorf("COLINK_NODE_MAX_TUNNELS must be positive"))
	}
	if c.Node.Location != nil && (math.IsNaN(c.Node.Location.Latitude) || math.IsInf(c.Node.Location.Latitude, 0) || c.Node.Location.Latitude < -90 || c.Node.Location.Latitude > 90 || math.IsNaN(c.Node.Location.Longitude) || math.IsInf(c.Node.Location.Longitude, 0) || c.Node.Location.Longitude < -180 || c.Node.Location.Longitude > 180) {
		validationErrors = append(validationErrors, fmt.Errorf("COLINK_NODE_LOCATION must be valid latitude,longitude"))
	}
	coordinatorURL, _ := url.Parse(c.Node.CoordinatorURL)
	if coordinatorURL != nil && coordinatorURL.Scheme != "http" && coordinatorURL.Scheme != "https" {
		validationErrors = append(validationErrors, fmt.Errorf("COLINK_NODE_COORDINATOR_URL must use http or https"))
	}
	return errors.Join(validationErrors...)
}

func (c DatabaseConfig) DSN() string {
	return c.DSNForDatabase(c.DBName)
}

func (c DatabaseConfig) DSNForDatabase(databaseName string) string {
	return fmt.Sprintf("host=%s port=%d user=%s password=%s dbname=%s sslmode=%s TimeZone=UTC", c.Host, c.Port, c.User, c.Password, databaseName, c.SSLMode)
}
