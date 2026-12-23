package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
	"gorm.io/gorm"

	"colink-server/internal/config"
	"colink-server/internal/model"
	"colink-server/internal/pkg"
	"colink-server/internal/repository"
)

const updateDownloadPath = "/api/v1/update/download"

// maxUpdateReleaseNotes caps how many versions an update check lists.
const maxUpdateReleaseNotes = 20

// releaseNotesPageSize leaves room for drafts and prereleases among the newest releases.
const releaseNotesPageSize = 40

const (
	updateArchitectureX64          = "x64"
	updateArchitectureARM64        = "arm64"
	updateArchitectureARM64V8A     = "arm64-v8a"
	updateArchitectureARMEABIV7A   = "armeabi-v7a"
	updateArchitectureAndroidX8664 = "x86_64"
	updateArchitectureAndroidX86   = "x86"
)

var updatePlatforms = map[string]struct{}{
	"android": {},
	"windows": {},
	"linux":   {},
	"macos":   {},
}

var updateArchitectureAliases = map[string]map[string]string{
	"windows": {
		"x64":     updateArchitectureX64,
		"x86_64":  updateArchitectureX64,
		"amd64":   updateArchitectureX64,
		"arm64":   updateArchitectureARM64,
		"aarch64": updateArchitectureARM64,
	},
	"linux": {
		"x64":     updateArchitectureX64,
		"x86_64":  updateArchitectureX64,
		"amd64":   updateArchitectureX64,
		"arm64":   updateArchitectureARM64,
		"aarch64": updateArchitectureARM64,
	},
	"macos": {
		"x64":     updateArchitectureX64,
		"x86_64":  updateArchitectureX64,
		"amd64":   updateArchitectureX64,
		"arm64":   updateArchitectureARM64,
		"aarch64": updateArchitectureARM64,
	},
	"android": {
		"arm64-v8a":  updateArchitectureARM64V8A,
		"armeabi-v7a": updateArchitectureARMEABIV7A,
		"x86_64":      updateArchitectureAndroidX8664,
		"x86":         updateArchitectureAndroidX86,
	},
}

type updateArchitectureToken struct {
	alias        string
	architecture string
}

var updateArchitectureTokens = map[string][]updateArchitectureToken{
	"windows": {
		{alias: "x86_64", architecture: updateArchitectureX64},
		{alias: "amd64", architecture: updateArchitectureX64},
		{alias: "x64", architecture: updateArchitectureX64},
		{alias: "aarch64", architecture: updateArchitectureARM64},
		{alias: "arm64", architecture: updateArchitectureARM64},
	},
	"linux": {
		{alias: "x86_64", architecture: updateArchitectureX64},
		{alias: "amd64", architecture: updateArchitectureX64},
		{alias: "x64", architecture: updateArchitectureX64},
		{alias: "aarch64", architecture: updateArchitectureARM64},
		{alias: "arm64", architecture: updateArchitectureARM64},
	},
	"macos": {
		{alias: "x86_64", architecture: updateArchitectureX64},
		{alias: "amd64", architecture: updateArchitectureX64},
		{alias: "x64", architecture: updateArchitectureX64},
		{alias: "aarch64", architecture: updateArchitectureARM64},
		{alias: "arm64", architecture: updateArchitectureARM64},
	},
	"android": {
		{alias: "arm64-v8a", architecture: updateArchitectureARM64V8A},
		{alias: "armeabi-v7a", architecture: updateArchitectureARMEABIV7A},
		{alias: "x86_64", architecture: updateArchitectureAndroidX8664},
		{alias: "x86", architecture: updateArchitectureAndroidX86},
	},
}

type UpdateCheckResult struct {
	HasUpdate bool                 `json:"hasUpdate"`
	Latest    *UpdateRelease       `json:"latest"`
	Releases  []UpdateReleaseNotes `json:"releases"`
}

// UpdateReleaseNotes describes one version between the client's version and the latest release.
type UpdateReleaseNotes struct {
	Version      string    `json:"version"`
	ReleaseNotes string    `json:"releaseNotes"`
	PublishedAt  time.Time `json:"publishedAt"`
}

type UpdateRelease struct {
	Version      string        `json:"version"`
	ReleaseNotes string        `json:"releaseNotes"`
	PublishedAt  time.Time     `json:"publishedAt"`
	Assets       []UpdateAsset `json:"assets"`
}

type UpdateAsset struct {
	Name        string `json:"name"`
	Size        int64  `json:"size"`
	DownloadURL string `json:"downloadUrl"`
	SHA256      string `json:"sha256,omitempty"`
}

type TauriManifest struct {
	Version   string `json:"version"`
	Notes     string `json:"notes"`
	PubDate   string `json:"pub_date"`
	Signature string `json:"signature"`
	URL       string `json:"url"`
	SHA256    string `json:"sha256,omitempty"`
}

type UpdateService struct {
	releaseRepo *repository.ReleaseRepository
	cfg         config.UpdateConfig
	log         *zap.Logger
	httpClient  *http.Client

	notesMu     sync.Mutex
	notesSynced map[string]string
}

type githubRelease struct {
	TagName     string        `json:"tag_name"`
	Draft       bool          `json:"draft"`
	Prerelease  bool          `json:"prerelease"`
	Body        string        `json:"body"`
	PublishedAt time.Time     `json:"published_at"`
	Assets      []githubAsset `json:"assets"`
}

type githubAsset struct {
	Name               string `json:"name"`
	Size               int64  `json:"size"`
	BrowserDownloadURL string `json:"browser_download_url"`
	UpdatedAt          time.Time `json:"updated_at"`
}

func NewUpdateService(releaseRepo *repository.ReleaseRepository, cfg config.UpdateConfig, log *zap.Logger) *UpdateService {
	return &UpdateService{
		releaseRepo: releaseRepo,
		cfg:         cfg,
		log:         log,
		httpClient:  newGitHubHTTPClient(cfg.Proxy),
		notesSynced: map[string]string{},
	}
}

func (s *UpdateService) CheckForUpdates(ctx context.Context) {
	for _, repo := range s.cfg.GitHub.Repos {
		if err := s.checkRepo(ctx, repo); err != nil {
			s.log.Error(
				"check update repository",
				zap.String("owner", repo.Owner),
				zap.String("repo", repo.Repo),
				zap.String("platform", repo.Platform),
				zap.Error(err),
			)
		}
	}
}

func (s *UpdateService) GetLatestRelease(platform, architecture, currentVersion string) (*UpdateCheckResult, error) {
	platform, err := normalizeUpdatePlatform(platform)
	if err != nil {
		return nil, err
	}

	legacyAndroid := platform == "android" && strings.TrimSpace(architecture) == ""
	if !legacyAndroid {
		architecture, err = normalizeUpdateArchitecture(platform, architecture)
		if err != nil {
			return nil, err
		}
	}

	release, err := s.releaseRepo.FindLatestByPlatform(platform)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return noUpdateResult(), nil
		}
		return nil, pkg.InternalError(err)
	}

	if strings.TrimSpace(currentVersion) != "" {
		if _, err := parseSemver(currentVersion); err != nil {
			return nil, pkg.NewAppError(http.StatusBadRequest, pkg.CodeInvalidParameter, "invalid parameter")
		}
		hasUpdate, err := isNewerVersion(release.Version, currentVersion)
		if err != nil {
			return nil, pkg.InternalError(err)
		}
		if !hasUpdate {
			return noUpdateResult(), nil
		}
	}

	assets, err := s.releaseRepo.FindAssetsByReleaseID(release.ID)
	if err != nil {
		return nil, pkg.InternalError(err)
	}

	asset, err := selectUpdateAsset(platform, architecture, legacyAndroid, assets)
	if err != nil {
		s.log.Warn(
			"release has ambiguous update assets",
			zap.String("platform", platform),
			zap.String("architecture", architecture),
			zap.String("version", release.Version),
			zap.Error(err),
		)
		return noUpdateResult(), nil
	}
	if asset == nil {
		return noUpdateResult(), nil
	}

	stored, err := s.releaseRepo.FindByPlatform(platform)
	if err != nil {
		return nil, pkg.InternalError(err)
	}

	return &UpdateCheckResult{
		HasUpdate: true,
		Latest:    releaseResult(release, *asset),
		Releases:  selectReleaseNotes(stored, release, currentVersion, maxUpdateReleaseNotes),
	}, nil
}

func noUpdateResult() *UpdateCheckResult {
	return &UpdateCheckResult{HasUpdate: false, Latest: nil, Releases: []UpdateReleaseNotes{}}
}

// selectReleaseNotes lists the versions newer than currentVersion up to and including latest,
// newest first and capped at limit. Without currentVersion only latest is listed.
func selectReleaseNotes(stored []model.AppRelease, latest *model.AppRelease, currentVersion string, limit int) []UpdateReleaseNotes {
	latestVersion, err := parseSemver(latest.Version)
	if err != nil {
		return []UpdateReleaseNotes{}
	}
	notes := []UpdateReleaseNotes{{Version: latest.Version, ReleaseNotes: latest.ReleaseNotes, PublishedAt: latest.PublishedAt}}
	if strings.TrimSpace(currentVersion) == "" {
		return notes
	}
	current, err := parseSemver(currentVersion)
	if err != nil {
		return notes
	}

	type versionedRelease struct {
		version semverValue
		release model.AppRelease
	}
	older := make([]versionedRelease, 0, len(stored))
	for _, release := range stored {
		version, err := parseSemver(release.Version)
		if err != nil || version.compare(current) <= 0 || version.compare(latestVersion) >= 0 {
			continue
		}
		older = append(older, versionedRelease{version: version, release: release})
	}
	slices.SortFunc(older, func(a, b versionedRelease) int { return b.version.compare(a.version) })
	for _, item := range older {
		if len(notes) >= limit {
			break
		}
		notes = append(notes, UpdateReleaseNotes{
			Version:      item.release.Version,
			ReleaseNotes: item.release.ReleaseNotes,
			PublishedAt:  item.release.PublishedAt,
		})
	}
	return notes
}

func (s *UpdateService) GetTauriManifest(target, arch, currentVersion string) (*TauriManifest, error) {
	if !strings.EqualFold(strings.TrimSpace(target), "windows") || strings.TrimSpace(arch) == "" {
		return nil, nil
	}
	architecture, err := normalizeUpdateArchitecture("windows", arch)
	if err != nil {
		return nil, nil
	}
	if _, err := parseSemver(currentVersion); err != nil {
		return nil, pkg.NewAppError(http.StatusBadRequest, pkg.CodeInvalidParameter, "invalid parameter")
	}

	release, err := s.releaseRepo.FindLatestByPlatform("windows")
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, pkg.InternalError(err)
	}

	hasUpdate, err := isNewerVersion(release.Version, currentVersion)
	if err != nil {
		return nil, pkg.InternalError(err)
	}
	if !hasUpdate {
		return nil, nil
	}

	assets, err := s.releaseRepo.FindAssetsByReleaseID(release.ID)
	if err != nil {
		return nil, pkg.InternalError(err)
	}
	archive, signature := selectTauriAssets(assets, architecture)
	if archive == nil || signature == nil {
		return nil, nil
	}
	archiveExists, err := cachedAssetExists(archive.FilePath)
	if err != nil {
		return nil, pkg.InternalError(err)
	}
	signatureExists, err := cachedAssetExists(signature.FilePath)
	if err != nil {
		return nil, pkg.InternalError(err)
	}
	if !archiveExists || !signatureExists {
		return nil, nil
	}

	signatureText, err := os.ReadFile(signature.FilePath)
	if err != nil {
		return nil, pkg.InternalError(err)
	}
	if strings.TrimSpace(string(signatureText)) == "" {
		return nil, nil
	}

	return &TauriManifest{
		Version:   release.Version,
		Notes:     release.ReleaseNotes,
		PubDate:   release.PublishedAt.UTC().Format(time.RFC3339Nano),
		Signature: strings.TrimSpace(string(signatureText)),
		URL:       buildDownloadURL(release.Platform, release.Version, archive.FileName),
		SHA256:    archive.SHA256,
	}, nil
}

func (s *UpdateService) GetAssetFilePath(platform, version, filename string) (string, error) {
	platform, err := normalizeUpdatePlatform(platform)
	if err != nil {
		return "", err
	}
	version, err = normalizeVersion(version)
	if err != nil {
		return "", pkg.NewAppError(http.StatusBadRequest, pkg.CodeInvalidParameter, "invalid parameter")
	}
	filename = strings.TrimSpace(filename)
	if filename == "" {
		return "", pkg.NewAppError(http.StatusNotFound, pkg.CodeUpdateAssetNotFound, "asset not found")
	}

	release, err := s.releaseRepo.FindByPlatformAndVersion(platform, version)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", pkg.NewAppError(http.StatusNotFound, pkg.CodeUpdateReleaseNotFound, "release not found")
		}
		return "", pkg.InternalError(err)
	}

	asset, err := s.releaseRepo.FindAssetByReleaseIDAndFileName(release.ID, filename)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", pkg.NewAppError(http.StatusNotFound, pkg.CodeUpdateAssetNotFound, "asset not found")
		}
		return "", pkg.InternalError(err)
	}

	return asset.FilePath, nil
}

func (s *UpdateService) checkRepo(ctx context.Context, repo config.GitHubRepoConfig) error {
	platform, err := normalizeUpdatePlatform(repo.Platform)
	if err != nil {
		return err
	}
	release, err := s.fetchLatestRelease(ctx, repo)
	if err != nil {
		return err
	}
	version, err := normalizeVersion(release.TagName)
	if err != nil {
		return fmt.Errorf("normalize release tag %q: %w", release.TagName, err)
	}

	existingAssets, err := s.releaseAssets(platform, version)
	if err != nil {
		return pkg.InternalError(err)
	}
	if len(release.Assets) == 0 {
		s.log.Warn("release has no assets", zap.String("platform", platform), zap.String("version", version))
		return nil
	}

	releaseAssets := filterReleaseAssets(platform, release.Assets)
	if len(releaseAssets) == 0 {
		s.log.Warn("release has no platform assets", zap.String("platform", platform), zap.String("version", version))
		return nil
	}

	assets, err := s.cacheAssets(ctx, platform, version, releaseAssets, existingAssets)
	if err != nil {
		return err
	}
	appRelease := &model.AppRelease{
		Platform:     platform,
		Version:      version,
		ReleaseNotes: release.Body,
		PublishedAt:  release.PublishedAt,
	}
	created, staleAssets, err := s.releaseRepo.CreateOrUpdateWithAssets(appRelease, assets)
	if err != nil {
		return pkg.InternalError(err)
	}
	s.removeStaleAssets(staleAssets)

	s.log.Info("synced app release", zap.String("platform", platform), zap.String("version", version), zap.Int("assets", len(assets)), zap.Bool("created", created))

	if err := s.syncReleaseNotes(ctx, repo, platform, version); err != nil {
		s.log.Warn("sync release notes", zap.String("platform", platform), zap.String("version", version), zap.Error(err))
	}
	return nil
}

// syncReleaseNotes stores the notes of earlier releases that are missing from the database.
// It contacts GitHub only once per process and repository, and again when the latest version changes.
func (s *UpdateService) syncReleaseNotes(ctx context.Context, repo config.GitHubRepoConfig, platform, latestVersion string) error {
	key := platform + "|" + strings.TrimSpace(repo.Owner) + "/" + strings.TrimSpace(repo.Repo)
	s.notesMu.Lock()
	synced := s.notesSynced[key] == latestVersion
	s.notesMu.Unlock()
	if synced {
		return nil
	}

	stored, err := s.releaseRepo.FindByPlatform(platform)
	if err != nil {
		return err
	}
	existing := make(map[string]struct{}, len(stored))
	for _, release := range stored {
		existing[release.Version] = struct{}{}
	}

	releases, err := s.fetchRecentReleases(ctx, repo)
	if err != nil {
		return err
	}
	missing := missingReleaseNotes(platform, releases, existing, latestVersion, maxUpdateReleaseNotes-1)
	for index := range missing {
		if err := s.releaseRepo.CreateNotesOnly(&missing[index]); err != nil {
			return err
		}
	}
	if len(missing) > 0 {
		s.log.Info("stored earlier release notes", zap.String("platform", platform), zap.Int("count", len(missing)))
	}

	s.notesMu.Lock()
	s.notesSynced[key] = latestVersion
	s.notesMu.Unlock()
	return nil
}

// missingReleaseNotes picks the newest published releases older than latestVersion, up to limit,
// and returns the ones not yet stored.
func missingReleaseNotes(platform string, releases []githubRelease, existing map[string]struct{}, latestVersion string, limit int) []model.AppRelease {
	latest, err := parseSemver(latestVersion)
	if err != nil {
		return nil
	}

	type candidate struct {
		version semverValue
		name    string
		release githubRelease
	}
	candidates := make([]candidate, 0, len(releases))
	seen := map[string]struct{}{}
	for _, release := range releases {
		if release.Draft || release.Prerelease {
			continue
		}
		name, err := normalizeVersion(release.TagName)
		if err != nil {
			continue
		}
		version, _ := parseSemver(name)
		if version.compare(latest) >= 0 {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		candidates = append(candidates, candidate{version: version, name: name, release: release})
	}
	slices.SortFunc(candidates, func(a, b candidate) int { return b.version.compare(a.version) })
	if len(candidates) > limit {
		candidates = candidates[:limit]
	}

	missing := make([]model.AppRelease, 0, len(candidates))
	for _, item := range candidates {
		if _, ok := existing[item.name]; ok {
			continue
		}
		missing = append(missing, model.AppRelease{
			Platform:     platform,
			Version:      item.name,
			ReleaseNotes: item.release.Body,
			PublishedAt:  item.release.PublishedAt,
		})
	}
	return missing
}

func (s *UpdateService) releaseAssets(platform, version string) (map[string]model.ReleaseAsset, error) {
	release, err := s.releaseRepo.FindByPlatformAndVersion(platform, version)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return map[string]model.ReleaseAsset{}, nil
	}
	if err != nil {
		return nil, err
	}

	assets, err := s.releaseRepo.FindAssetsByReleaseID(release.ID)
	if err != nil {
		return nil, err
	}
	assetsByName := make(map[string]model.ReleaseAsset, len(assets))
	for _, asset := range assets {
		assetsByName[asset.FileName] = asset
	}
	return assetsByName, nil
}

func filterReleaseAssets(platform string, assets []githubAsset) []githubAsset {
	filtered := make([]githubAsset, 0, len(assets))
	for _, asset := range assets {
		if matchesPlatformAsset(platform, asset.Name) {
			filtered = append(filtered, asset)
		}
	}
	return filtered
}

func matchesPlatformAsset(platform, name string) bool {
	extension := strings.ToLower(filepath.Ext(name))
	switch platform {
	case "android":
		return extension == ".apk"
	case "windows":
		return extension == ".exe" || extension == ".msi" ||
			strings.HasSuffix(strings.ToLower(name), ".nsis.zip") ||
			strings.HasSuffix(strings.ToLower(name), ".nsis.zip.sig")
	case "linux":
		return extension == ".deb" || extension == ".appimage"
	case "macos":
		return extension == ".dmg"
	default:
		return false
	}
}

func (s *UpdateService) fetchLatestRelease(ctx context.Context, repo config.GitHubRepoConfig) (*githubRelease, error) {
	owner := strings.TrimSpace(repo.Owner)
	name := strings.TrimSpace(repo.Repo)
	if owner == "" || name == "" {
		return nil, pkg.NewAppError(http.StatusBadRequest, pkg.CodeInvalidParameter, "invalid parameter")
	}

	apiURL := fmt.Sprintf("https://api.github.com/repos/%s/%s/releases/latest", url.PathEscape(owner), url.PathEscape(name))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, err
	}
	s.authorizeGitHub(req)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "colink-server")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("github latest release status %d", resp.StatusCode)
	}

	var release githubRelease
	if err := json.NewDecoder(resp.Body).Decode(&release); err != nil {
		return nil, err
	}
	return &release, nil
}

func (s *UpdateService) fetchRecentReleases(ctx context.Context, repo config.GitHubRepoConfig) ([]githubRelease, error) {
	owner := strings.TrimSpace(repo.Owner)
	name := strings.TrimSpace(repo.Repo)
	if owner == "" || name == "" {
		return nil, pkg.NewAppError(http.StatusBadRequest, pkg.CodeInvalidParameter, "invalid parameter")
	}

	apiURL := fmt.Sprintf("https://api.github.com/repos/%s/%s/releases?per_page=%d", url.PathEscape(owner), url.PathEscape(name), releaseNotesPageSize)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, err
	}
	s.authorizeGitHub(req)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "colink-server")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("github releases status %d", resp.StatusCode)
	}

	var releases []githubRelease
	if err := json.NewDecoder(resp.Body).Decode(&releases); err != nil {
		return nil, err
	}
	return releases, nil
}

func (s *UpdateService) cacheAssets(ctx context.Context, platform, version string, assets []githubAsset, existingAssets map[string]model.ReleaseAsset) ([]model.ReleaseAsset, error) {
	targetDir := filepath.Join(s.cfg.StoragePath, platform, version)
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return nil, err
	}

	cached := make([]model.ReleaseAsset, 0, len(assets))
	for _, asset := range assets {
		fileName, err := cleanAssetFileName(asset.Name)
		if err != nil {
			return nil, err
		}
		filePath := filepath.Join(targetDir, fileName)
		existingAsset, exists := existingAssets[fileName]
		downloaded, err := s.ensureAssetCached(ctx, asset, filePath, assetNeedsRefresh(asset, existingAsset, exists))
		if err != nil {
			return nil, err
		}
		info, err := os.Stat(filePath)
		if err != nil {
			return nil, err
		}
		sha256 := strings.TrimSpace(existingAsset.SHA256)
		if downloaded || sha256 == "" {
			sha256, err = sha256File(filePath)
			if err != nil {
				return nil, err
			}
		}
		cached = append(cached, model.ReleaseAsset{
			FileName:        fileName,
			FileSize:        info.Size(),
			FilePath:        filePath,
			SHA256:          sha256,
			SourceUpdatedAt: &asset.UpdatedAt,
		})
	}

	return cached, nil
}

func assetNeedsRefresh(asset githubAsset, existing model.ReleaseAsset, exists bool) bool {
	return !exists || existing.SourceUpdatedAt == nil || !asset.UpdatedAt.Equal(*existing.SourceUpdatedAt)
}

func (s *UpdateService) ensureAssetCached(ctx context.Context, asset githubAsset, filePath string, refresh bool) (bool, error) {
	if !refresh {
		if info, err := os.Stat(filePath); err == nil && asset.Size >= 0 && info.Size() == asset.Size {
			return false, nil
		}
	}

	tmpPath := filePath + ".tmp"
	if err := s.downloadAsset(ctx, asset, tmpPath); err != nil {
		_ = os.Remove(tmpPath)
		return false, err
	}
	if asset.Size >= 0 {
		info, err := os.Stat(tmpPath)
		if err != nil {
			_ = os.Remove(tmpPath)
			return false, err
		}
		if info.Size() != asset.Size {
			_ = os.Remove(tmpPath)
			return false, fmt.Errorf("asset size mismatch for %s: got %d want %d", asset.Name, info.Size(), asset.Size)
		}
	}
	_ = os.Remove(filePath)
	if err := os.Rename(tmpPath, filePath); err != nil {
		return false, err
	}
	return true, nil
}

func (s *UpdateService) removeStaleAssets(assets []model.ReleaseAsset) {
	for _, asset := range assets {
		if err := os.Remove(asset.FilePath); err != nil && !errors.Is(err, os.ErrNotExist) {
			s.log.Warn("remove stale release asset", zap.String("path", asset.FilePath), zap.Error(err))
		}
	}
}

func (s *UpdateService) downloadAsset(ctx context.Context, asset githubAsset, tmpPath string) error {
	if strings.TrimSpace(asset.BrowserDownloadURL) == "" {
		return fmt.Errorf("asset %q has no download url", asset.Name)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, asset.BrowserDownloadURL, nil)
	if err != nil {
		return err
	}
	s.authorizeGitHub(req)
	req.Header.Set("Accept", "application/octet-stream")
	req.Header.Set("User-Agent", "colink-server")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("download asset %q status %d", asset.Name, resp.StatusCode)
	}

	output, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer output.Close()
	_, err = io.Copy(output, resp.Body)
	return err
}

func sha256File(filePath string) (string, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return "", err
	}
	defer file.Close()

	hasher := sha256.New()
	if _, err := io.Copy(hasher, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func releaseResult(release *model.AppRelease, asset model.ReleaseAsset) *UpdateRelease {
	return &UpdateRelease{
		Version:      release.Version,
		ReleaseNotes: release.ReleaseNotes,
		PublishedAt:  release.PublishedAt,
		Assets: []UpdateAsset{{
			Name:        asset.FileName,
			Size:        asset.FileSize,
			DownloadURL: buildDownloadURL(release.Platform, release.Version, asset.FileName),
			SHA256:      asset.SHA256,
		}},
	}
}

func (s *UpdateService) authorizeGitHub(req *http.Request) {
	if token := strings.TrimSpace(s.cfg.GitHub.Token); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
}

func normalizeUpdatePlatform(platform string) (string, error) {
	normalized := strings.ToLower(strings.TrimSpace(platform))
	if _, ok := updatePlatforms[normalized]; !ok {
		return "", pkg.NewAppError(http.StatusBadRequest, pkg.CodeUpdatePlatformNotSupported, "platform not supported")
	}
	return normalized, nil
}

func normalizeUpdateArchitecture(platform, architecture string) (string, error) {
	normalized := strings.ToLower(strings.TrimSpace(architecture))
	if normalized == "" && (platform == "windows" || platform == "linux") {
		return updateArchitectureX64, nil
	}

	canonical, ok := updateArchitectureAliases[platform][normalized]
	if !ok {
		return "", pkg.NewAppError(http.StatusBadRequest, pkg.CodeInvalidParameter, "invalid parameter")
	}
	return canonical, nil
}

func normalizeVersion(version string) (string, error) {
	normalized := strings.TrimSpace(version)
	normalized = strings.TrimPrefix(normalized, "v")
	normalized = strings.TrimPrefix(normalized, "V")
	if normalized == "" {
		return "", fmt.Errorf("empty version")
	}
	if _, err := parseSemver(normalized); err != nil {
		return "", err
	}
	return normalized, nil
}

func isNewerVersion(latestVersion, currentVersion string) (bool, error) {
	latest, err := parseSemver(latestVersion)
	if err != nil {
		return false, err
	}
	current, err := parseSemver(currentVersion)
	if err != nil {
		return false, err
	}
	return latest.compare(current) > 0, nil
}

type semverValue struct {
	major int
	minor int
	patch int
}

func parseSemver(version string) (semverValue, error) {
	normalized := strings.TrimSpace(version)
	normalized = strings.TrimPrefix(normalized, "v")
	normalized = strings.TrimPrefix(normalized, "V")
	if index := strings.IndexAny(normalized, "+-"); index >= 0 {
		normalized = normalized[:index]
	}
	parts := strings.Split(normalized, ".")
	if len(parts) != 3 {
		return semverValue{}, fmt.Errorf("invalid semver %q", version)
	}

	values := [3]int{}
	for index, part := range parts {
		value, err := strconv.Atoi(part)
		if err != nil || value < 0 {
			return semverValue{}, fmt.Errorf("invalid semver %q", version)
		}
		values[index] = value
	}

	return semverValue{major: values[0], minor: values[1], patch: values[2]}, nil
}

func (v semverValue) compare(other semverValue) int {
	if v.major != other.major {
		return v.major - other.major
	}
	if v.minor != other.minor {
		return v.minor - other.minor
	}
	return v.patch - other.patch
}

func buildDownloadURL(platform, version, fileName string) string {
	return fmt.Sprintf(
		"%s/%s/%s/%s",
		updateDownloadPath,
		url.PathEscape(platform),
		url.PathEscape(version),
		url.PathEscape(fileName),
	)
}

func selectUpdateAsset(platform, architecture string, legacyAndroid bool, assets []model.ReleaseAsset) (*model.ReleaseAsset, error) {
	if legacyAndroid {
		return selectLegacyAndroidAsset(assets)
	}

	asset, err := selectArchitectureAsset(platform, architecture, assets)
	if err != nil || asset != nil || platform != "android" {
		return asset, err
	}
	return selectUniversalAndroidAsset(assets)
}

func selectLegacyAndroidAsset(assets []model.ReleaseAsset) (*model.ReleaseAsset, error) {
	for index := range assets {
		asset := &assets[index]
		if updateAssetPriority("android", asset.FileName) == 0 && assetArchitecture("android", asset.FileName) != "" {
			return nil, nil
		}
	}
	return selectUniversalAndroidAsset(assets)
}

func selectArchitectureAsset(platform, architecture string, assets []model.ReleaseAsset) (*model.ReleaseAsset, error) {
	for priority := 0; priority <= 1; priority++ {
		matches := make([]*model.ReleaseAsset, 0, 1)
		for index := range assets {
			asset := &assets[index]
			if updateAssetPriority(platform, asset.FileName) != priority || assetArchitecture(platform, asset.FileName) != architecture {
				continue
			}
			matches = append(matches, asset)
		}
		switch len(matches) {
		case 0:
			continue
		case 1:
			return matches[0], nil
		default:
			return nil, fmt.Errorf("multiple priority-%d assets for %s/%s", priority, platform, architecture)
		}
	}
	return nil, nil
}

func selectUniversalAndroidAsset(assets []model.ReleaseAsset) (*model.ReleaseAsset, error) {
	matches := make([]*model.ReleaseAsset, 0, 1)
	for index := range assets {
		asset := &assets[index]
		if updateAssetPriority("android", asset.FileName) == 0 && assetArchitecture("android", asset.FileName) == "" {
			matches = append(matches, asset)
		}
	}
	switch len(matches) {
	case 0:
		return nil, nil
	case 1:
		return matches[0], nil
	default:
		return nil, fmt.Errorf("multiple universal Android APKs")
	}
}

func updateAssetPriority(platform, name string) int {
	lowerName := strings.ToLower(name)
	switch platform {
	case "windows":
		switch {
		case strings.HasSuffix(lowerName, ".exe"):
			return 0
		case strings.HasSuffix(lowerName, ".msi"):
			return 1
		}
	case "android":
		if strings.HasSuffix(lowerName, ".apk") {
			return 0
		}
	case "linux":
		switch {
		case strings.HasSuffix(lowerName, ".deb"):
			return 0
		case strings.HasSuffix(lowerName, ".appimage"):
			return 1
		}
	case "macos":
		if strings.HasSuffix(lowerName, ".dmg") {
			return 0
		}
	}
	return -1
}

func assetArchitecture(platform, name string) string {
	for _, token := range updateArchitectureTokens[platform] {
		if containsAssetToken(name, token.alias) {
			return token.architecture
		}
	}
	return ""
}

func containsAssetToken(name, token string) bool {
	lowerName := strings.ToLower(name)
	for offset := 0; ; {
		index := strings.Index(lowerName[offset:], token)
		if index < 0 {
			return false
		}
		index += offset
		end := index + len(token)
		if (index == 0 || !isAssetTokenCharacter(lowerName[index-1])) &&
			(end == len(lowerName) || !isAssetTokenCharacter(lowerName[end])) {
			return true
		}
		offset = end
	}
}

func isAssetTokenCharacter(value byte) bool {
	return value >= 'a' && value <= 'z' || value >= '0' && value <= '9'
}

func selectTauriAssets(assets []model.ReleaseAsset, architecture string) (*model.ReleaseAsset, *model.ReleaseAsset) {
	if architecture != updateArchitectureX64 && architecture != updateArchitectureARM64 {
		return nil, nil
	}
	architectures := []string{architecture}
	if architecture == updateArchitectureX64 {
		architectures = append(architectures, "")
	}
	for _, candidate := range architectures {
		var archive *model.ReleaseAsset
		var signature *model.ReleaseAsset
		for index := range assets {
			asset := &assets[index]
			if assetArchitecture("windows", asset.FileName) != candidate {
				continue
			}
			name := strings.ToLower(asset.FileName)
			switch {
			case strings.HasSuffix(name, ".nsis.zip"):
				if archive != nil {
					return nil, nil
				}
				archive = asset
			case strings.HasSuffix(name, ".nsis.zip.sig"):
				if signature != nil {
					return nil, nil
				}
				signature = asset
			}
		}
		// Never mix an incomplete explicit pair with historical unnamed assets.
		if archive != nil || signature != nil {
			return archive, signature
		}
	}
	return nil, nil
}

func cachedAssetExists(filePath string) (bool, error) {
	info, err := os.Stat(filePath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return info.Mode().IsRegular(), nil
}

func cleanAssetFileName(name string) (string, error) {
	normalized := strings.ReplaceAll(strings.TrimSpace(name), "\\", "/")
	fileName := path.Base(normalized)
	if fileName == "." || fileName == "/" || fileName == "" {
		return "", fmt.Errorf("invalid asset file name %q", name)
	}
	return fileName, nil
}

func newGitHubHTTPClient(proxy config.ProxyConfig) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = proxyFunc(proxy)
	return &http.Client{
		Transport: transport,
		Timeout:   10 * time.Minute,
	}
}

func proxyFunc(proxy config.ProxyConfig) func(*http.Request) (*url.URL, error) {
	return func(req *http.Request) (*url.URL, error) {
		if req.URL == nil || proxyBypass(req.URL.Hostname(), proxy.NoProxy) {
			return nil, nil
		}

		proxyURL := proxy.HTTP
		if req.URL.Scheme == "https" && strings.TrimSpace(proxy.HTTPS) != "" {
			proxyURL = proxy.HTTPS
		}
		if strings.TrimSpace(proxyURL) == "" {
			return nil, nil
		}
		return url.Parse(proxyURL)
	}
}

func proxyBypass(host string, noProxy string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		return false
	}
	for _, entry := range strings.Split(noProxy, ",") {
		entry = strings.ToLower(strings.TrimSpace(entry))
		if entry == "" {
			continue
		}
		if entry == "*" || entry == host {
			return true
		}
		if strings.HasPrefix(entry, ".") && strings.HasSuffix(host, entry) {
			return true
		}
		if strings.HasPrefix(host, entry+".") {
			return true
		}
	}
	return false
}
