package service

import (
	"slices"
	"testing"
	"time"

	"colink-server/internal/model"
)

func releaseVersions(notes []UpdateReleaseNotes) []string {
	versions := make([]string, 0, len(notes))
	for _, note := range notes {
		versions = append(versions, note.Version)
	}
	return versions
}

func TestSelectReleaseNotes(t *testing.T) {
	day := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	stored := []model.AppRelease{
		{Version: "1.1.0", PublishedAt: day},
		{Version: "1.2.0", PublishedAt: day.AddDate(0, 0, 1)},
		{Version: "1.10.0", PublishedAt: day.AddDate(0, 0, 9)},
		{Version: "1.2.1", PublishedAt: day.AddDate(0, 0, 2)},
		{Version: "1.9.0", PublishedAt: day.AddDate(0, 0, 8)},
		{Version: "2.0.0", PublishedAt: day.AddDate(0, 0, 10)},
		{Version: "not-semver", PublishedAt: day},
	}
	latest := &model.AppRelease{Version: "1.10.0", ReleaseNotes: "latest notes", PublishedAt: day.AddDate(0, 0, 9)}

	for _, test := range []struct {
		name    string
		current string
		limit   int
		want    []string
	}{
		{name: "between current and latest", current: "1.1.0", limit: 20, want: []string{"1.10.0", "1.9.0", "1.2.1", "1.2.0"}},
		{name: "v prefix", current: "v1.2.0", limit: 20, want: []string{"1.10.0", "1.9.0", "1.2.1"}},
		{name: "limit keeps newest", current: "1.0.0", limit: 2, want: []string{"1.10.0", "1.9.0"}},
		{name: "no current version", current: "", limit: 20, want: []string{"1.10.0"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			notes := selectReleaseNotes(stored, latest, test.current, test.limit)
			if got := releaseVersions(notes); !slices.Equal(got, test.want) {
				t.Fatalf("versions = %v, want %v", got, test.want)
			}
			if notes[0].ReleaseNotes != "latest notes" {
				t.Fatalf("first entry = %+v, want latest release", notes[0])
			}
		})
	}
}

func TestMissingReleaseNotes(t *testing.T) {
	releases := []githubRelease{
		{TagName: "v1.5.0", Body: "next"},
		{TagName: "v1.4.0", Body: "latest"},
		{TagName: "v1.4.0-rc.1", Prerelease: true},
		{TagName: "v1.3.9", Draft: true},
		{TagName: "v1.3.1", Body: "stored"},
		{TagName: "v1.3.0", Body: "three"},
		{TagName: "nightly"},
		{TagName: "v1.2.0", Body: "two"},
		{TagName: "v1.1.0", Body: "one"},
	}
	existing := map[string]struct{}{"1.4.0": {}, "1.3.1": {}}

	missing := missingReleaseNotes("android", releases, existing, "1.4.0", 3)
	var got []string
	for _, release := range missing {
		if release.Platform != "android" {
			t.Fatalf("platform = %q, want android", release.Platform)
		}
		got = append(got, release.Version+":"+release.ReleaseNotes)
	}
	// The three newest earlier versions are 1.3.1, 1.3.0 and 1.2.0; 1.3.1 is already stored.
	if want := []string{"1.3.0:three", "1.2.0:two"}; !slices.Equal(got, want) {
		t.Fatalf("missing = %v, want %v", got, want)
	}
}
