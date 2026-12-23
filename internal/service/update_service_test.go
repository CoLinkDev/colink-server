package service

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"colink-server/internal/model"
	"colink-server/internal/pkg"
	"colink-server/internal/repository"
)

func TestNormalizeVersion(t *testing.T) {
	tests := map[string]string{
		"1.2.3":        "1.2.3",
		"v1.2.3":       "1.2.3",
		"V1.2.3":       "1.2.3",
		"  v1.2.3  ":   "1.2.3",
		"v1.2.3-beta":  "1.2.3-beta",
		"v1.2.3+build": "1.2.3+build",
	}

	for raw, want := range tests {
		got, err := normalizeVersion(raw)
		if err != nil {
			t.Fatalf("normalizeVersion(%q): %v", raw, err)
		}
		if got != want {
			t.Fatalf("normalizeVersion(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestNormalizeVersionRejectsInvalidSemver(t *testing.T) {
	for _, raw := range []string{"", "1.2", "1.2.x", "version-1.2.3"} {
		if _, err := normalizeVersion(raw); err == nil {
			t.Fatalf("expected normalizeVersion(%q) to fail", raw)
		}
	}
}

func TestCompareSemver(t *testing.T) {
	tests := []struct {
		left  string
		right string
		want  int
	}{
		{left: "1.2.4", right: "1.2.3", want: 1},
		{left: "1.3.0", right: "1.2.9", want: 1},
		{left: "2.0.0", right: "1.9.9", want: 1},
		{left: "1.2.3", right: "1.2.3", want: 0},
		{left: "1.2.3", right: "1.2.4", want: -1},
		{left: "v1.2.3-beta", right: "1.2.3", want: 0},
	}

	for _, tt := range tests {
		left, err := parseSemver(tt.left)
		if err != nil {
			t.Fatalf("parseSemver(%q): %v", tt.left, err)
		}
		right, err := parseSemver(tt.right)
		if err != nil {
			t.Fatalf("parseSemver(%q): %v", tt.right, err)
		}
		got := sign(left.compare(right))
		if got != tt.want {
			t.Fatalf("compare %q vs %q = %d, want %d", tt.left, tt.right, got, tt.want)
		}
	}
}

func TestFilterReleaseAssets(t *testing.T) {
	assets := []githubAsset{
		{Name: "CoLink_1.2.7_x64-setup.exe"},
		{Name: "CoLink_1.2.7_x64_en-US.msi"},
		{Name: "CoLink_1.2.7_x64-setup.nsis.zip"},
		{Name: "CoLink_1.2.7_x64-setup.nsis.zip.sig"},
		{Name: "CoLink_1.2.7_amd64.deb"},
		{Name: "CoLink_1.2.7_amd64.AppImage"},
		{Name: "CoLink.Desktop_1.2.7_aarch64.dmg"},
		{Name: "CoLink.Desktop_1.2.7_x64.dmg"},
		{Name: "app-release.apk"},
	}

	tests := []struct {
		platform string
		count    int
	}{
		{platform: "android", count: 1},
		{platform: "windows", count: 4},
		{platform: "linux", count: 2},
		{platform: "macos", count: 2},
	}

	for _, test := range tests {
		t.Run(test.platform, func(t *testing.T) {
			if actual := len(filterReleaseAssets(test.platform, assets)); actual != test.count {
				t.Fatalf("filtered %d assets, want %d", actual, test.count)
			}
		})
	}
}

func TestSelectTauriAssets(t *testing.T) {
	const (
		x64Archive   = "CoLink_1.2.7_x64-setup.nsis.zip"
		x64Signature = x64Archive + ".sig"
		armArchive   = "CoLink_1.2.7_arm64-setup.nsis.zip"
		armSignature = armArchive + ".sig"
		oldArchive   = "CoLink_1.2.7-setup.nsis.zip"
		oldSignature = oldArchive + ".sig"
	)
	mixed := []string{x64Archive, x64Signature, armArchive, armSignature}
	tests := []struct {
		name          string
		architecture  string
		files         []string
		wantArchive   string
		wantSignature string
	}{
		{name: "mixed x64", architecture: updateArchitectureX64, files: mixed, wantArchive: x64Archive, wantSignature: x64Signature},
		{name: "mixed arm64", architecture: updateArchitectureARM64, files: mixed, wantArchive: armArchive, wantSignature: armSignature},
		{name: "legacy x64", architecture: updateArchitectureX64, files: []string{oldArchive, oldSignature}, wantArchive: oldArchive, wantSignature: oldSignature},
		{name: "legacy arm64 rejected", architecture: updateArchitectureARM64, files: []string{oldArchive, oldSignature}},
		{name: "explicit x64 preferred", architecture: updateArchitectureX64, files: []string{oldArchive, oldSignature, x64Archive, x64Signature}, wantArchive: x64Archive, wantSignature: x64Signature},
		{name: "legacy x64 alongside arm64", architecture: updateArchitectureX64, files: []string{oldArchive, oldSignature, armArchive, armSignature}, wantArchive: oldArchive, wantSignature: oldSignature},
		{name: "x64 rejects arm64", architecture: updateArchitectureX64, files: []string{armArchive, armSignature}},
		{name: "arm64 rejects x64", architecture: updateArchitectureARM64, files: []string{x64Archive, x64Signature}},
		{name: "archive only", architecture: updateArchitectureX64, files: []string{x64Archive}, wantArchive: x64Archive},
		{name: "signature only", architecture: updateArchitectureX64, files: []string{x64Signature}, wantSignature: x64Signature},
		{name: "x64 missing matching signature", architecture: updateArchitectureX64, files: []string{x64Archive, armSignature}, wantArchive: x64Archive},
		{name: "arm64 missing matching signature", architecture: updateArchitectureARM64, files: []string{armArchive, x64Signature}, wantArchive: armArchive},
		{name: "incomplete explicit archive blocks legacy fallback", architecture: updateArchitectureX64, files: []string{x64Archive, oldArchive, oldSignature}, wantArchive: x64Archive},
		{name: "incomplete explicit signature blocks legacy fallback", architecture: updateArchitectureX64, files: []string{x64Signature, oldArchive, oldSignature}, wantSignature: x64Signature},
		{name: "ambiguous x64 archives", architecture: updateArchitectureX64, files: []string{x64Archive, x64Signature, "CoLink_1.2.7_x64-full.nsis.zip", oldArchive, oldSignature}},
		{name: "ambiguous x64 signatures", architecture: updateArchitectureX64, files: []string{x64Archive, x64Signature, "CoLink_1.2.7_x64-full.nsis.zip.sig"}},
		{name: "ambiguous arm64 archives", architecture: updateArchitectureARM64, files: []string{armArchive, armSignature, "CoLink_1.2.7_arm64-full.nsis.zip"}},
		{name: "ambiguous arm64 signatures", architecture: updateArchitectureARM64, files: []string{armArchive, armSignature, "CoLink_1.2.7_arm64-full.nsis.zip.sig"}},
		{name: "ambiguous legacy archives", architecture: updateArchitectureX64, files: []string{oldArchive, oldSignature, "CoLink_1.2.7-full.nsis.zip"}},
		{name: "ambiguous legacy signatures", architecture: updateArchitectureX64, files: []string{oldArchive, oldSignature, "CoLink_1.2.7-full.nsis.zip.sig"}},
		{name: "other architecture ambiguity ignored", architecture: updateArchitectureX64, files: []string{x64Archive, x64Signature, armArchive, armSignature, "CoLink_1.2.7_arm64-full.nsis.zip"}, wantArchive: x64Archive, wantSignature: x64Signature},
		{name: "unrelated installer ignored", architecture: updateArchitectureX64, files: []string{"CoLink_1.2.7_x64-setup.exe", oldArchive, oldSignature}, wantArchive: oldArchive, wantSignature: oldSignature},
		{name: "case insensitive architecture alias", architecture: updateArchitectureARM64, files: []string{"CoLink_AARCH64-setup.NSIS.ZIP", "CoLink_AARCH64-setup.NSIS.ZIP.SIG"}, wantArchive: "CoLink_AARCH64-setup.NSIS.ZIP", wantSignature: "CoLink_AARCH64-setup.NSIS.ZIP.SIG"},
		{name: "empty architecture rejected", files: []string{oldArchive, oldSignature}},
		{name: "unknown architecture rejected", architecture: "unknown", files: mixed},
		{name: "no assets", architecture: updateArchitectureX64},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assets := make([]model.ReleaseAsset, len(test.files))
			for i, name := range test.files {
				assets[i].FileName = name
			}
			// Selection must not depend on the release's asset ordering.
			for _, reverse := range []bool{false, true} {
				if reverse {
					slices.Reverse(assets)
				}
				archive, signature := selectTauriAssets(assets, test.architecture)
				var archiveName, signatureName string
				if archive != nil {
					archiveName = archive.FileName
				}
				if signature != nil {
					signatureName = signature.FileName
				}
				if archiveName != test.wantArchive || signatureName != test.wantSignature {
					t.Fatalf("selectTauriAssets(reverse=%t) = (%q, %q), want (%q, %q)", reverse, archiveName, signatureName, test.wantArchive, test.wantSignature)
				}
			}
		})
	}
}

func TestGetTauriManifestRejectsInvalidCurrentVersionBeforeLookup(t *testing.T) {
	service := &UpdateService{}
	for _, arch := range []string{"x86_64", "x64", "amd64", "aarch64", "arm64", " AARCH64 "} {
		t.Run(arch, func(t *testing.T) {
			_, err := service.GetTauriManifest(" WINDOWS ", arch, "invalid")
			var appErr *pkg.AppError
			if !errors.As(err, &appErr) {
				t.Fatalf("GetTauriManifest() error = %v, want AppError", err)
			}
			if appErr.HTTPStatus != http.StatusBadRequest || appErr.Code != pkg.CodeInvalidParameter {
				t.Fatalf("GetTauriManifest() error = (%d, %d), want (%d, %d)", appErr.HTTPStatus, appErr.Code, http.StatusBadRequest, pkg.CodeInvalidParameter)
			}
		})
	}
}

func TestGetTauriManifestUnsupportedTargetOrArchitecture(t *testing.T) {
	service := &UpdateService{}
	for _, test := range []struct {
		target string
		arch   string
	}{
		{target: "linux", arch: "x86_64"},
		{target: "darwin", arch: "aarch64"},
		{target: "", arch: "x86_64"},
		{target: "windows", arch: ""},
		{target: "windows", arch: "  "},
		{target: "windows", arch: "unknown"},
		{target: "windows", arch: "x86"},
		{target: "windows", arch: "arm64-v8a"},
	} {
		t.Run(test.target+"/"+test.arch, func(t *testing.T) {
			for _, version := range []string{"1.2.6", "invalid"} {
				manifest, err := service.GetTauriManifest(test.target, test.arch, version)
				if manifest != nil || err != nil {
					t.Fatalf("GetTauriManifest(%q, %q, %q) = %#v, %v; want nil, nil", test.target, test.arch, version, manifest, err)
				}
			}
		})
	}
}

func TestGetTauriManifestSelectsArchitecture(t *testing.T) {
	assets := []model.ReleaseAsset{
		{FileName: "CoLink_1.2.7_x64-setup.nsis.zip", SHA256: "x64-checksum"},
		{FileName: "CoLink_1.2.7_x64-setup.nsis.zip.sig"},
		{FileName: "CoLink_1.2.7_arm64-setup.nsis.zip", SHA256: "arm64-checksum"},
		{FileName: "CoLink_1.2.7_arm64-setup.nsis.zip.sig"},
	}
	cacheDir := t.TempDir()
	for i := range assets {
		assets[i].FilePath = filepath.Join(cacheDir, assets[i].FileName)
		if err := os.WriteFile(assets[i].FilePath, []byte("  "+assets[i].FileName+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	release := model.AppRelease{
		Platform: "windows", Version: "1.2.7", ReleaseNotes: "release notes",
		PublishedAt: time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC),
	}
	// Supply repository query results without a running database or new dependencies.
	db, err := gorm.Open(postgres.New(postgres.Config{DSN: "host=localhost user=test dbname=test sslmode=disable"}), &gorm.Config{DisableAutomaticPing: true})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := db.Callback().Query().Replace("gorm:query", func(tx *gorm.DB) {
		switch dest := tx.Statement.Dest.(type) {
		case *model.AppRelease:
			*dest = release
		case *[]model.ReleaseAsset:
			*dest = assets
		default:
			t.Fatalf("unexpected query destination %T", dest)
		}
	}); err != nil {
		t.Fatal(err)
	}
	service := &UpdateService{releaseRepo: repository.NewReleaseRepository(db)}
	for _, test := range []struct {
		arch  string
		index int
	}{
		{arch: "x86_64", index: 0},
		{arch: "x64", index: 0},
		{arch: "amd64", index: 0},
		{arch: "aarch64", index: 2},
		{arch: "arm64", index: 2},
		{arch: " AARCH64 ", index: 2},
	} {
		t.Run(test.arch, func(t *testing.T) {
			manifest, err := service.GetTauriManifest(" WINDOWS ", test.arch, "1.2.6")
			if err != nil || manifest == nil {
				t.Fatalf("GetTauriManifest() = %#v, %v; want manifest", manifest, err)
			}
			want := TauriManifest{
				Version: "1.2.7", Notes: "release notes", PubDate: "2026-01-01T00:00:00Z",
				URL:       "/api/v1/update/download/windows/1.2.7/" + assets[test.index].FileName,
				Signature: assets[test.index+1].FileName, SHA256: assets[test.index].SHA256,
			}
			if *manifest != want {
				t.Fatalf("manifest = %#v, want %#v", *manifest, want)
			}
		})
	}
	for _, version := range []string{"1.2.7", "1.2.8"} {
		manifest, err := service.GetTauriManifest("windows", "aarch64", version)
		if manifest != nil || err != nil {
			t.Fatalf("GetTauriManifest(currentVersion=%q) = %#v, %v; want nil, nil", version, manifest, err)
		}
	}
	// An x64 signature must not complete an ARM64 archive's manifest.
	assets = assets[:3]
	manifest, err := service.GetTauriManifest("windows", "aarch64", "1.2.6")
	if manifest != nil || err != nil {
		t.Fatalf("GetTauriManifest(missing ARM64 signature) = %#v, %v; want nil, nil", manifest, err)
	}
}

func TestSha256File(t *testing.T) {
	filePath := filepath.Join(t.TempDir(), "asset.bin")
	if err := os.WriteFile(filePath, []byte("hello"), 0o600); err != nil {
		t.Fatalf("write test asset: %v", err)
	}

	got, err := sha256File(filePath)
	if err != nil {
		t.Fatalf("sha256File: %v", err)
	}

	const want = "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824"
	if got != want {
		t.Fatalf("sha256File() = %q, want %q", got, want)
	}
}

func TestEnsureAssetCachedReportsDownloads(t *testing.T) {
	service := &UpdateService{}
	filePath := filepath.Join(t.TempDir(), "asset.bin")
	if err := os.WriteFile(filePath, []byte("hello"), 0o600); err != nil {
		t.Fatalf("write cached asset: %v", err)
	}

	downloaded, err := service.ensureAssetCached(context.Background(), githubAsset{
		Name: "asset.bin",
		Size: 5,
	}, filePath, false)
	if err != nil {
		t.Fatalf("ensureAssetCached: %v", err)
	}
	if downloaded {
		t.Fatal("ensureAssetCached reported a download for a valid cached asset")
	}
}

func TestNormalizeUpdateArchitecture(t *testing.T) {
	tests := []struct {
		platform string
		input    string
		want     string
	}{
		{platform: "windows", input: "", want: updateArchitectureX64},
		{platform: "windows", input: "amd64", want: updateArchitectureX64},
		{platform: "windows", input: "aarch64", want: updateArchitectureARM64},
		{platform: "linux", input: "", want: updateArchitectureX64},
		{platform: "linux", input: "x86_64", want: updateArchitectureX64},
		{platform: "linux", input: "arm64", want: updateArchitectureARM64},
		{platform: "macos", input: "x64", want: updateArchitectureX64},
		{platform: "macos", input: "arm64", want: updateArchitectureARM64},
		{platform: "android", input: "arm64-v8a", want: updateArchitectureARM64V8A},
		{platform: "android", input: "x86", want: updateArchitectureAndroidX86},
	}

	for _, test := range tests {
		got, err := normalizeUpdateArchitecture(test.platform, test.input)
		if err != nil {
			t.Fatalf("normalizeUpdateArchitecture(%q, %q): %v", test.platform, test.input, err)
		}
		if got != test.want {
			t.Fatalf("normalizeUpdateArchitecture(%q, %q) = %q, want %q", test.platform, test.input, got, test.want)
		}
	}

	for _, test := range []struct {
		platform string
		input    string
	}{
		{platform: "android", input: "arm64"},
		{platform: "windows", input: "arm64-v8a"},
	} {
		if _, err := normalizeUpdateArchitecture(test.platform, test.input); err == nil {
			t.Fatalf("expected normalizeUpdateArchitecture(%q, %q) to fail", test.platform, test.input)
		}
	}
}

func TestSelectUpdateAsset(t *testing.T) {
	assets := []model.ReleaseAsset{
		{FileName: "CoLink_1.2.7_x64-setup.exe"},
		{FileName: "CoLink_1.2.7_x64-setup.nsis.zip"},
		{FileName: "CoLink_1.2.7_x64-setup.nsis.zip.sig"},
		{FileName: "CoLink_1.2.7_arm64-setup.exe"},
		{FileName: "CoLink_1.2.7_amd64.deb"},
		{FileName: "CoLink_1.2.7_arm64.AppImage"},
		{FileName: "CoLink.Desktop_1.2.7_aarch64.dmg"},
		{FileName: "CoLink.Desktop_1.2.7_x64.dmg"},
		{FileName: "colink-arm64-v8a-release.apk"},
		{FileName: "colink-armeabi-v7a-release.apk"},
		{FileName: "colink-universal-release.apk"},
	}

	tests := []struct {
		name          string
		platform      string
		architecture  string
		legacyAndroid bool
		want          string
	}{
		{name: "windows x64 installer", platform: "windows", architecture: updateArchitectureX64, want: "CoLink_1.2.7_x64-setup.exe"},
		{name: "windows arm64 installer", platform: "windows", architecture: updateArchitectureARM64, want: "CoLink_1.2.7_arm64-setup.exe"},
		{name: "linux historical amd64", platform: "linux", architecture: updateArchitectureX64, want: "CoLink_1.2.7_amd64.deb"},
		{name: "linux arm64 fallback", platform: "linux", architecture: updateArchitectureARM64, want: "CoLink_1.2.7_arm64.AppImage"},
		{name: "macos arm64 disk image", platform: "macos", architecture: updateArchitectureARM64, want: "CoLink.Desktop_1.2.7_aarch64.dmg"},
		{name: "macos x64 disk image", platform: "macos", architecture: updateArchitectureX64, want: "CoLink.Desktop_1.2.7_x64.dmg"},
		{name: "android split", platform: "android", architecture: updateArchitectureARM64V8A, want: "colink-arm64-v8a-release.apk"},
		{name: "android universal fallback", platform: "android", architecture: updateArchitectureAndroidX8664, want: "colink-universal-release.apk"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			asset, err := selectUpdateAsset(test.platform, test.architecture, test.legacyAndroid, assets)
			if err != nil {
				t.Fatal(err)
			}
			if asset == nil || asset.FileName != test.want {
				t.Fatalf("selected asset = %#v, want %q", asset, test.want)
			}
		})
	}
}

func TestSelectUpdateAssetLegacyAndroidSkipsSplitReleases(t *testing.T) {
	assets := []model.ReleaseAsset{
		{FileName: "colink-arm64-v8a-release.apk"},
		{FileName: "colink-universal-release.apk"},
	}
	asset, err := selectUpdateAsset("android", "", true, assets)
	if err != nil || asset != nil {
		t.Fatalf("selectUpdateAsset() = %#v, %v; want no update", asset, err)
	}
}

func TestSelectUpdateAssetLegacyAndroidUsesUniversalRelease(t *testing.T) {
	assets := []model.ReleaseAsset{{FileName: "colink-universal-release.apk"}}
	asset, err := selectUpdateAsset("android", "", true, assets)
	if err != nil || asset == nil || asset.FileName != "colink-universal-release.apk" {
		t.Fatalf("selectUpdateAsset() = %#v, %v; want universal APK", asset, err)
	}
}

func TestSelectUpdateAssetRejectsAmbiguousCandidates(t *testing.T) {
	assets := []model.ReleaseAsset{
		{FileName: "CoLink_1.2.7_x64-setup.exe"},
		{FileName: "CoLink_1.2.7_x64-full.exe"},
	}
	asset, err := selectUpdateAsset("windows", updateArchitectureX64, false, assets)
	if err == nil || asset != nil {
		t.Fatalf("selectUpdateAsset() = %#v, %v; want ambiguity error", asset, err)
	}
}

func TestIsNewerVersion(t *testing.T) {
	tests := []struct {
		latest  string
		current string
		want    bool
	}{
		{latest: "1.2.4", current: "1.2.3", want: true},
		{latest: "1.2.3", current: "1.2.3", want: false},
		{latest: "1.2.3", current: "1.2.4", want: false},
	}

	for _, test := range tests {
		actual, err := isNewerVersion(test.latest, test.current)
		if err != nil {
			t.Fatalf("isNewerVersion(%q, %q): %v", test.latest, test.current, err)
		}
		if actual != test.want {
			t.Fatalf("isNewerVersion(%q, %q) = %t, want %t", test.latest, test.current, actual, test.want)
		}
	}
}

func TestAssetNeedsRefresh(t *testing.T) {
	previous := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	asset := githubAsset{UpdatedAt: previous.Add(time.Hour)}
	if !assetNeedsRefresh(asset, model.ReleaseAsset{}, false) {
		t.Fatal("expected new asset to be downloaded")
	}
	if !assetNeedsRefresh(asset, model.ReleaseAsset{}, true) {
		t.Fatal("expected legacy asset to be downloaded")
	}
	if !assetNeedsRefresh(asset, model.ReleaseAsset{SourceUpdatedAt: &previous}, true) {
		t.Fatal("expected changed source asset to be downloaded")
	}
	if assetNeedsRefresh(asset, model.ReleaseAsset{SourceUpdatedAt: &asset.UpdatedAt}, true) {
		t.Fatal("expected unchanged source asset to be reused")
	}
}

func sign(value int) int {
	switch {
	case value > 0:
		return 1
	case value < 0:
		return -1
	default:
		return 0
	}
}
