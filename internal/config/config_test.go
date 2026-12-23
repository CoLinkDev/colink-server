package config

import (
	"crypto/ed25519"
	"encoding/base64"
	"os"
	"strings"
	"testing"
	"time"
)

func TestLoadUpdateGitHubRepos(t *testing.T) {
	defaultRepos := []GitHubRepoConfig{
		{Owner: "CoLinkDev", Repo: "colink-android", Platform: "android"},
		{Owner: "CoLinkDev", Repo: "colink-desktop", Platform: "windows"},
		{Owner: "CoLinkDev", Repo: "colink-desktop", Platform: "linux"},
		{Owner: "CoLinkDev", Repo: "colink-desktop", Platform: "macos"},
	}

	tests := []struct {
		name      string
		value     *string
		want      []GitHubRepoConfig
		wantError bool
	}{
		{name: "unset", want: defaultRepos},
		{name: "empty", value: stringPointer(""), want: defaultRepos},
		{name: "custom override", value: stringPointer("Example:client:macos"), want: []GitHubRepoConfig{{Owner: "Example", Repo: "client", Platform: "macos"}}},
		{name: "separators only", value: stringPointer(","), want: []GitHubRepoConfig{}},
		{name: "invalid entry", value: stringPointer("invalid-entry"), wantError: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.value == nil {
				if previous, ok := os.LookupEnv("COLINK_UPDATE_GITHUB_REPOS"); ok {
					t.Cleanup(func() { _ = os.Setenv("COLINK_UPDATE_GITHUB_REPOS", previous) })
				} else {
					t.Cleanup(func() { _ = os.Unsetenv("COLINK_UPDATE_GITHUB_REPOS") })
				}
				_ = os.Unsetenv("COLINK_UPDATE_GITHUB_REPOS")
			} else {
				t.Setenv("COLINK_UPDATE_GITHUB_REPOS", *tt.value)
			}

			cfg, err := Load()
			if tt.wantError {
				if err == nil {
					t.Fatal("expected an error")
				}
				if !strings.Contains(err.Error(), "COLINK_UPDATE_GITHUB_REPOS") {
					t.Fatalf("expected error to mention COLINK_UPDATE_GITHUB_REPOS, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("load config: %v", err)
			}
			if len(cfg.Update.GitHub.Repos) != len(tt.want) {
				t.Fatalf("expected %d repos, got %#v", len(tt.want), cfg.Update.GitHub.Repos)
			}
			for index := range tt.want {
				if cfg.Update.GitHub.Repos[index] != tt.want[index] {
					t.Fatalf("expected repos %#v, got %#v", tt.want, cfg.Update.GitHub.Repos)
				}
			}
		})
	}
}

func TestLoadNoProxy(t *testing.T) {
	tests := []struct {
		name  string
		value *string
		want  string
	}{
		{name: "unset", want: defaultNoProxy},
		{name: "empty", value: stringPointer(""), want: defaultNoProxy},
		{name: "custom override", value: stringPointer("localhost,example.internal"), want: "localhost,example.internal"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.value == nil {
				if previous, ok := os.LookupEnv("COLINK_NO_PROXY"); ok {
					t.Cleanup(func() { _ = os.Setenv("COLINK_NO_PROXY", previous) })
				} else {
					t.Cleanup(func() { _ = os.Unsetenv("COLINK_NO_PROXY") })
				}
				_ = os.Unsetenv("COLINK_NO_PROXY")
			} else {
				t.Setenv("COLINK_NO_PROXY", *tt.value)
			}

			cfg, err := Load()
			if err != nil {
				t.Fatalf("load config: %v", err)
			}
			if cfg.Update.Proxy.NoProxy != tt.want {
				t.Fatalf("expected no-proxy value %q, got %q", tt.want, cfg.Update.Proxy.NoProxy)
			}
		})
	}
}

func stringPointer(value string) *string {
	return &value
}

func TestLoadDeviceLimit(t *testing.T) {
	tests := []struct {
		name      string
		value     string
		want      int
		wantError bool
	}{
		{name: "default", value: "", want: 20},
		{name: "override", value: "25", want: 25},
		{name: "zero", value: "0", wantError: true},
		{name: "negative", value: "-1", wantError: true},
		{name: "not an integer", value: "many", wantError: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("COLINK_DEVICE_LIMIT", tt.value)

			cfg, err := Load()
			if tt.wantError {
				if err == nil {
					t.Fatal("expected an error")
				}
				return
			}
			if err != nil {
				t.Fatalf("load config: %v", err)
			}
			if cfg.Device.Limit != tt.want {
				t.Fatalf("expected device limit %d, got %d", tt.want, cfg.Device.Limit)
			}
		})
	}
}

func TestLoadWebSocketDefaultsAndOverrides(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		t.Setenv("COLINK_WS_TICKET_RATE_LIMIT", "")
		t.Setenv("COLINK_WS_MAX_MESSAGE_BYTES", "")

		cfg, err := Load()
		if err != nil {
			t.Fatalf("load config: %v", err)
		}
		if cfg.WS.TicketRateLimit != 20 {
			t.Fatalf("expected ticket rate limit 20, got %d", cfg.WS.TicketRateLimit)
		}
		if cfg.WS.MaxMessageBytes != 8*1024*1024 {
			t.Fatalf("expected max message bytes %d, got %d", 8*1024*1024, cfg.WS.MaxMessageBytes)
		}
	})

	t.Run("overrides", func(t *testing.T) {
		t.Setenv("COLINK_WS_TICKET_RATE_LIMIT", "30")
		t.Setenv("COLINK_WS_MAX_MESSAGE_BYTES", "16777216")

		cfg, err := Load()
		if err != nil {
			t.Fatalf("load config: %v", err)
		}
		if cfg.WS.TicketRateLimit != 30 {
			t.Fatalf("expected ticket rate limit 30, got %d", cfg.WS.TicketRateLimit)
		}
		if cfg.WS.MaxMessageBytes != 16777216 {
			t.Fatalf("expected max message bytes 16777216, got %d", cfg.WS.MaxMessageBytes)
		}
	})
}

func TestLoadRejectsInvalidTypedConfiguration(t *testing.T) {
	tests := []struct {
		key   string
		value string
	}{
		{key: "COLINK_SERVER_PORT", value: "not-a-port"},
		{key: "COLINK_SERVER_PORT", value: "65536"},
		{key: "COLINK_DATABASE_PORT", value: "0"},
		{key: "COLINK_DATABASE_CONNECT_TIMEOUT", value: "later"},
		{key: "COLINK_DATABASE_CONNECT_TIMEOUT", value: "0s"},
		{key: "COLINK_JWT_ACCESS_TTL", value: "forever"},
		{key: "COLINK_JWT_REFRESH_TTL", value: "-1h"},
		{key: "COLINK_WS_TICKET_TTL", value: "0s"},
		{key: "COLINK_WS_TICKET_RATE_LIMIT", value: "0"},
		{key: "COLINK_WS_TICKET_RATE_LIMIT", value: "many"},
		{key: "COLINK_WS_MAX_MESSAGE_BYTES", value: "-1"},
		{key: "COLINK_WS_MAX_MESSAGE_BYTES", value: "huge"},
		{key: "COLINK_UPDATE_CHECK_INTERVAL", value: "0s"},
		{key: "COLINK_NOTES_ATTACHMENT_RETENTION", value: "167h59m59s"},
		{key: "COLINK_TUNNEL_ENABLED", value: "sometimes"},
		{key: "COLINK_TUNNEL_MAX_BYTES", value: "-1"},
		{key: "COLINK_TUNNEL_PAIRING_TIMEOUT", value: "0s"},
		{key: "COLINK_NODE_MAX_TUNNELS", value: "0"},
		{key: "COLINK_NODE_LOCATION", value: "91,0"},
	}

	for _, tt := range tests {
		t.Run(tt.key+"="+tt.value, func(t *testing.T) {
			t.Setenv(tt.key, tt.value)

			_, err := Load()
			if err == nil {
				t.Fatal("expected an error")
			}
			if !strings.Contains(err.Error(), tt.key) {
				t.Fatalf("expected error to mention %s, got %v", tt.key, err)
			}
		})
	}
}

func TestLoadRejectsAccessTTLLongerThanRefreshTTL(t *testing.T) {
	t.Setenv("COLINK_JWT_ACCESS_TTL", "73h")
	t.Setenv("COLINK_JWT_REFRESH_TTL", "72h")

	_, err := Load()
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "COLINK_JWT_ACCESS_TTL") {
		t.Fatalf("expected access TTL error, got %v", err)
	}
}

func TestLoadKeepsCurrentAccessTTLDefault(t *testing.T) {
	t.Setenv("COLINK_JWT_ACCESS_TTL", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if cfg.JWT.AccessTTL != 72*time.Hour {
		t.Fatalf("expected access TTL %s, got %s", 72*time.Hour, cfg.JWT.AccessTTL)
	}
}

func TestLoadTunnelDefaultsDisabled(t *testing.T) {
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Tunnel.Enabled {
		t.Fatal("tunnels must be off by default")
	}
	if cfg.Tunnel.ExchangeWindow != 120*time.Second || cfg.Tunnel.TicketTTL != 30*time.Second {
		t.Fatalf("unexpected tunnel time defaults: %+v", cfg.Tunnel)
	}
	if cfg.Tunnel.ConcurrentLimit != 10 || cfg.Tunnel.AllocationRateLimit != 30 {
		t.Fatalf("unexpected tunnel quota defaults: %+v", cfg.Tunnel)
	}
	if cfg.Internal.Addr != ":8082" {
		t.Fatalf("unexpected internal API address: %s", cfg.Internal.Addr)
	}
}

func TestLoadTunnelSigningAndNodeConfiguration(t *testing.T) {
	seed := make([]byte, ed25519.SeedSize)
	for index := range seed {
		seed[index] = byte(index)
	}
	private := ed25519.NewKeyFromSeed(seed)
	t.Setenv("COLINK_TUNNEL_ENABLED", "true")
	t.Setenv("COLINK_TUNNEL_SIGNING_KID", "test")
	t.Setenv("COLINK_TUNNEL_SIGNING_KEYS", `{"test":"`+base64.StdEncoding.EncodeToString(seed)+`"}`)
	t.Setenv("COLINK_NODE_TOKEN", "credential")
	t.Setenv("COLINK_NODE_LOCATION", "35.68,139.77")
	t.Setenv("COLINK_NODE_MAX_TUNNELS", "4321")

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Tunnel.SigningKID != "test" {
		t.Fatalf("unexpected tunnel configuration: %+v", cfg.Tunnel)
	}
	if string(cfg.Tunnel.SigningKeys["test"]) != string(private) || cfg.Internal.NodeToken != "credential" || cfg.Node.Token != "credential" {
		t.Fatal("tunnel security configuration was not decoded correctly")
	}
	if cfg.Node.Location == nil || cfg.Node.Location.Latitude != 35.68 || cfg.Node.Location.Longitude != 139.77 || cfg.Node.MaxTunnels != 4321 {
		t.Fatalf("unexpected node configuration: %+v", cfg.Node)
	}
}

func TestLoadEnabledTunnelRequiresSecurityConfiguration(t *testing.T) {
	t.Setenv("COLINK_TUNNEL_ENABLED", "true")

	_, err := Load()
	if err == nil {
		t.Fatal("expected enabled tunnel validation error")
	}
	for _, key := range []string{"COLINK_TUNNEL_SIGNING_KID", "COLINK_NODE_TOKEN"} {
		if !strings.Contains(err.Error(), key) {
			t.Fatalf("expected error to mention %s: %v", key, err)
		}
	}
}

func TestValidateTunnelNode(t *testing.T) {
	cfg := &Config{Node: NodeConfig{
		PublicURL:      "wss://node.example/colink-node",
		CoordinatorURL: "https://coordinator.internal:8082", Token: "secret", MaxTunnels: 1000,
	}}
	if err := cfg.ValidateTunnelNode(); err != nil {
		t.Fatalf("valid node config rejected: %v", err)
	}
	cfg.Node.PublicURL = "wss://user@node.example/path?secret=yes"
	if err := cfg.ValidateTunnelNode(); err == nil || !strings.Contains(err.Error(), "COLINK_NODE_PUBLIC_URL") {
		t.Fatalf("expected public URL validation error, got %v", err)
	}
}
