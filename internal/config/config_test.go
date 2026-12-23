package config

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSettingsHideSecrets(t *testing.T) {
	settings := Settings{BotToken: "token-secret", MongoDBURI: "mongodb://user:pass@host", StorageDir: "storage", APIURL: DefaultAPIURL}
	var logs bytes.Buffer
	slog.New(slog.NewTextHandler(&logs, nil)).Info("settings", "settings", settings)
	for _, text := range []string{
		fmt.Sprint(settings), fmt.Sprintf("%v", settings), fmt.Sprintf("%+v", settings),
		fmt.Sprintf("%#v", settings), logs.String(),
	} {
		if strings.Contains(text, "token-secret") || strings.Contains(text, "pass@host") {
			t.Fatalf("secret leaked: %s", text)
		}
	}
}

func TestValidate(t *testing.T) {
	cases := []struct {
		name     string
		settings Settings
		want     string
	}{
		{"ok", Settings{BotToken: "t", MongoDBURI: "m", APIURL: "http://x"}, ""},
		{"missing both", Settings{APIURL: "http://x"}, "Set the required credentials in the environment or .env: SKYPIXEL_BOT_TOKEN, SKYPIXEL_MONGODB_URI"},
		{"bad url", Settings{BotToken: "t", MongoDBURI: "m", APIURL: "ftp://x"}, "SKYPIXEL_API_URL must start with http:// or https://."},
	}
	for _, tc := range cases {
		err := tc.settings.Validate()
		got := ""
		if err != nil {
			got = err.Error()
		}
		if got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestEnvFileErrorsHideCredentials(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	for _, line := range []string{
		"SKYPIXEL_BOT_TOKEN=\"marker",
		"SKYPIXEL_MONGODB_URI='marker",
		"BAD!KEY=x\nSKYPIXEL_BOT_TOKEN=marker",
	} {
		if err := os.WriteFile(path, []byte(line), 0600); err != nil {
			t.Fatal(err)
		}
		err := LoadEnvFile(path)
		if err == nil || strings.Contains(err.Error(), "marker") || !strings.Contains(err.Error(), path) {
			t.Fatal("expected an error naming the file without revealing its contents")
		}
	}
}
