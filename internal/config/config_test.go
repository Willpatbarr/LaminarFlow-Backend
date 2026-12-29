package config

import (
	"errors"
	"testing"
)

// Load reads process environment, so each case sets exactly the variables it
// cares about and t.Setenv restores them afterwards. t.Setenv also fails the
// test if it is ever run in parallel, which is the correct guard here.
func setEnv(t *testing.T, vars map[string]string) {
	t.Helper()

	for _, key := range []string{"PORT", "DATABASE_URL", "MIGRATE_ON_STARTUP", "FRONTEND_DIR", "ATTACHMENT_DIR", "MAX_ATTACHMENT_BYTES",
		"GITHUB_TOKEN", "GITHUB_REPOS", "GITHUB_ACCOUNT"} {
		t.Setenv(key, vars[key])
	}
}

// There is deliberately no default database URL: silently connecting to the
// wrong database is worse than refusing to start.
func TestLoadRequiresDatabaseURL(t *testing.T) {
	setEnv(t, map[string]string{})

	if _, err := Load(); !errors.Is(err, ErrMissingDatabaseURL) {
		t.Fatalf("Load() error = %v, want ErrMissingDatabaseURL", err)
	}
}

func TestLoadDefaults(t *testing.T) {
	setEnv(t, map[string]string{"DATABASE_URL": "postgres://localhost/db"})

	cfg, err := Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	if cfg.Port != DefaultPort {
		t.Errorf("Port = %q, want %q", cfg.Port, DefaultPort)
	}
	// Off unless explicitly enabled: an unattended restart must not reshape the
	// database on its own.
	if cfg.MigrateOnStartup {
		t.Error("MigrateOnStartup defaulted to true")
	}
	// Empty means the embedded bundle, which is what a deployed binary uses.
	if cfg.FrontendDir != "" {
		t.Errorf("FrontendDir = %q, want empty", cfg.FrontendDir)
	}
}

func TestLoadReadsEveryValue(t *testing.T) {
	setEnv(t, map[string]string{
		"PORT":               "9999",
		"DATABASE_URL":       "postgres://example/db",
		"MIGRATE_ON_STARTUP": "true",
		"FRONTEND_DIR":       "/srv/bundle",
	})

	cfg, err := Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	if cfg.Port != "9999" {
		t.Errorf("Port = %q, want %q", cfg.Port, "9999")
	}
	if cfg.DatabaseURL != "postgres://example/db" {
		t.Errorf("DatabaseURL = %q", cfg.DatabaseURL)
	}
	if !cfg.MigrateOnStartup {
		t.Error("MigrateOnStartup = false, want true")
	}
	if cfg.FrontendDir != "/srv/bundle" {
		t.Errorf("FrontendDir = %q, want %q", cfg.FrontendDir, "/srv/bundle")
	}
}

// Anything other than exactly "true" leaves migrations off. The safe direction
// is the one a typo lands in.
func TestMigrateOnStartupOnlyAcceptsTrue(t *testing.T) {
	for _, value := range []string{"", "false", "1", "yes", "TRUE", "True", "on"} {
		t.Run("value="+value, func(t *testing.T) {
			setEnv(t, map[string]string{
				"DATABASE_URL":       "postgres://localhost/db",
				"MIGRATE_ON_STARTUP": value,
			})

			cfg, err := Load()
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if cfg.MigrateOnStartup {
				t.Errorf("MIGRATE_ON_STARTUP=%q enabled migrations", value)
			}
		})
	}
}

// An empty PORT must fall back rather than producing a bind address of ":".
func TestEmptyPortFallsBackToDefault(t *testing.T) {
	setEnv(t, map[string]string{
		"DATABASE_URL": "postgres://localhost/db",
		"PORT":         "",
	})

	cfg, err := Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Port != DefaultPort {
		t.Errorf("Port = %q, want %q", cfg.Port, DefaultPort)
	}
}

// A failed Load must not hand back a half-populated Config that a caller could
// mistake for a usable one.
func TestFailedLoadReturnsZeroConfig(t *testing.T) {
	setEnv(t, map[string]string{"PORT": "9999"})

	cfg, err := Load()
	if err == nil {
		t.Fatal("Load succeeded without DATABASE_URL")
	}
	if cfg != (Config{}) {
		t.Errorf("Load returned %+v on error, want the zero Config", cfg)
	}
}

func TestLoadAttachmentSettings(t *testing.T) {
	base := map[string]string{"DATABASE_URL": "postgres://localhost/db"}

	setEnv(t, base)
	cfg, err := Load()
	if err != nil || cfg.AttachmentDir != DefaultAttachmentDir || cfg.MaxAttachmentBytes != DefaultMaxAttachmentBytes {
		t.Fatalf("defaults = %q, %d, %v", cfg.AttachmentDir, cfg.MaxAttachmentBytes, err)
	}

	setEnv(t, map[string]string{"DATABASE_URL": base["DATABASE_URL"], "ATTACHMENT_DIR": "/data/files", "MAX_ATTACHMENT_BYTES": "1048576"})
	cfg, err = Load()
	if err != nil || cfg.AttachmentDir != "/data/files" || cfg.MaxAttachmentBytes != 1<<20 {
		t.Fatalf("set = %q, %d, %v", cfg.AttachmentDir, cfg.MaxAttachmentBytes, err)
	}

	// A limit that does not parse stops the server rather than silently uncapping uploads.
	for _, bad := range []string{"lots", "0", "-5", "1.5"} {
		setEnv(t, map[string]string{"DATABASE_URL": base["DATABASE_URL"], "MAX_ATTACHMENT_BYTES": bad})
		if _, err := Load(); err == nil {
			t.Errorf("MAX_ATTACHMENT_BYTES=%q was accepted", bad)
		}
	}
}

func TestLoadGitHubSettings(t *testing.T) {
	env := func(token, repos, account string) map[string]string {
		return map[string]string{"DATABASE_URL": "postgres://localhost/db",
			"GITHUB_TOKEN": token, "GITHUB_REPOS": repos, "GITHUB_ACCOUNT": account}
	}

	setEnv(t, env("", "", ""))
	if cfg, err := Load(); err != nil || cfg.GitHubEnabled() {
		t.Fatalf("unset: enabled %v, %v", cfg.GitHubEnabled(), err)
	}

	setEnv(t, env("tok", "o/one, o/two.x ,", "me@example.test"))
	cfg, err := Load()
	if err != nil || !cfg.GitHubEnabled() {
		t.Fatalf("set: enabled %v, %v", cfg.GitHubEnabled(), err)
	}
	if got := cfg.GitHubRepoList(); len(got) != 2 || got[0] != "o/one" || got[1] != "o/two.x" {
		t.Errorf("repos = %q", got)
	}

	for name, e := range map[string]map[string]string{
		"no token":     env("", "o/r", "me@example.test"),
		"no repos":     env("tok", "", "me@example.test"),
		"only a comma": env("tok", ",", "me@example.test"),
		"no account":   env("tok", "o/r", ""),
		"a bare name":  env("tok", "repo", "me@example.test"),
		"a path":       env("tok", "o/r/../../user", "me@example.test"),
	} {
		setEnv(t, e)
		if _, err := Load(); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}
