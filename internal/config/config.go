// Package config reads the bot's settings from the environment and .env.
package config

import (
	"errors"
	"log/slog"
	"os"
	"strings"

	"github.com/joho/godotenv"
)

// DefaultAPIURL is the RagingEnby API on the same host, which skips Cloudflare.
const DefaultAPIURL string = "http://127.0.0.1:8001"

// EnvFile is the dotenv file read from the working directory at startup.
const EnvFile string = ".env"

// Error is a settings problem that stops startup. Its message is shown to
// the operator as is, so it is a full sentence.
type Error struct{ Message string }

func (e *Error) Error() string { return e.Message }

// Settings holds the values the bot reads once at startup.
type Settings struct {
	BotToken   string
	MongoDBURI string
	StorageDir string
	APIURL     string
}

// String hides the bot token and the MongoDB URI, as the Python dataclass's
// repr did.
func (s Settings) String() string {
	return "Settings(storage_dir=" + s.StorageDir + ", api_url=" + s.APIURL + ")"
}

// GoString hides the secrets from %#v too.
func (s Settings) GoString() string { return s.String() }

// LogValue hides the secrets from slog.
func (s Settings) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("storage_dir", s.StorageDir),
		slog.String("api_url", s.APIURL),
	)
}

// LoadEnvFile copies variables from path into the environment. Variables that
// are already set keep their value. A missing file is not an error.
func LoadEnvFile(path string) error {
	err := godotenv.Load(path)
	if err == nil || errors.Is(err, os.ErrNotExist) {
		return nil
	}
	// Parser errors can quote the value or even the remaining file. They
	// reach stderr before the redacting log handlers are installed.
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return pathErr
	}
	return &Error{Message: "Cannot load " + path + ". Check the variable names and quotes."}
}

// Load builds Settings from the environment.
func Load() Settings {
	storage, ok := os.LookupEnv("SKYPIXEL_STORAGE_DIR")
	if !ok {
		storage = "storage"
	} else if storage == "" {
		storage = "."
	}
	apiURL, ok2 := os.LookupEnv("SKYPIXEL_API_URL")
	if !ok2 {
		apiURL = DefaultAPIURL
	}
	return Settings{
		BotToken:   os.Getenv("SKYPIXEL_BOT_TOKEN"),
		MongoDBURI: os.Getenv("SKYPIXEL_MONGODB_URI"),
		StorageDir: storage,
		APIURL:     strings.TrimRight(apiURL, "/"),
	}
}

// Validate reports missing credentials or a malformed API URL.
func (s Settings) Validate() error {
	var missing []string
	if s.BotToken == "" {
		missing = append(missing, "SKYPIXEL_BOT_TOKEN")
	}
	if s.MongoDBURI == "" {
		missing = append(missing, "SKYPIXEL_MONGODB_URI")
	}
	if len(missing) > 0 {
		return &Error{Message: "Set the required credentials in the environment or .env: " +
			strings.Join(missing, ", ")}
	}
	if !strings.HasPrefix(s.APIURL, "http://") && !strings.HasPrefix(s.APIURL, "https://") {
		return &Error{Message: "SKYPIXEL_API_URL must start with http:// or https://."}
	}
	return nil
}
