package config

import (
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultMailAttachmentBytes int64 = 20 << 20
	DefaultMailMessageBytes    int64 = 28 << 20
)

// Config contains runtime configuration. Secrets are passed through the
// environment in development and should be injected by a secret manager in
// production.
type Config struct {
	HTTPAddr                  string
	DatabaseURL               string
	FileStorageDir            string
	BackupDir                 string
	OpenAPIDocURL             string
	AccessTokenTTL            time.Duration
	RefreshTokenTTL           time.Duration
	InvitationTTL             time.Duration
	MaxUploadBytes            int64
	MaxMailAttachmentBytes    int64
	MaxMailMessageBytes       int64
	CORSOrigins               []string
	DeepSeekBaseURL           string
	DeepSeekModel             string
	EncryptionKey             string
	SecretManagerMode         string
	VaultAddress              string
	VaultToken                string
	VaultTransitKey           string
	VaultNamespace            string
	Environment               string
	InitialLawyerEmail        string
	InitialLawyerPasswordFile string
	FLKEnabled                bool
	SpugMailTemplateCode      string
}

func Load() (Config, error) {
	databaseURL, err := ResolveDatabaseURL(os.Getenv("JURIONA_DATABASE_URL"))
	if err != nil {
		return Config{}, err
	}
	environment := envString("JURIONA_ENV", "development")
	secretManagerMode := envString("JURIONA_SECRET_MANAGER", "local")
	if strings.EqualFold(environment, "production") && (strings.EqualFold(secretManagerMode, "local") || strings.EqualFold(secretManagerMode, "local_aes_gcm")) {
		return Config{}, fmt.Errorf("production requires JURIONA_SECRET_MANAGER=vault or another KMS-backed provider")
	}

	maxUploadBytes, err := envInt64("JURIONA_MAX_UPLOAD_BYTES", 100<<20)
	if err != nil {
		return Config{}, err
	}
	attachmentLimit, err := envInt64("JURIONA_MAX_MAIL_ATTACHMENT_BYTES", DefaultMailAttachmentBytes)
	if err != nil {
		return Config{}, err
	}
	messageLimit, err := envInt64("JURIONA_MAX_MAIL_MESSAGE_BYTES", DefaultMailMessageBytes)
	if err != nil {
		return Config{}, err
	}
	accessTTL, err := envDuration("JURIONA_ACCESS_TOKEN_TTL", 15*time.Minute)
	if err != nil {
		return Config{}, err
	}
	refreshTTL, err := envDuration("JURIONA_REFRESH_TOKEN_TTL", 30*24*time.Hour)
	if err != nil {
		return Config{}, err
	}
	invitationTTL, err := envDuration("JURIONA_INVITATION_TTL", 72*time.Hour)
	if err != nil {
		return Config{}, err
	}
	flkEnabled, err := strconv.ParseBool(envString("JURIONA_FLK_ENABLED", "true"))
	if err != nil {
		return Config{}, fmt.Errorf("JURIONA_FLK_ENABLED must be a boolean")
	}
	spugMailTemplateCode := strings.TrimSpace(os.Getenv("JURIONA_SPUG_MAIL_TEMPLATE_CODE"))
	if spugMailTemplateCode != "" && (len(spugMailTemplateCode) > 128 || strings.ContainsAny(spugMailTemplateCode, `/\\?#`)) {
		return Config{}, fmt.Errorf("JURIONA_SPUG_MAIL_TEMPLATE_CODE is invalid")
	}

	return Config{
		HTTPAddr:                  envString("JURIONA_HTTP_ADDR", ":9852"),
		DatabaseURL:               databaseURL,
		FileStorageDir:            envString("JURIONA_FILE_STORAGE_DIR", "./data/files"),
		BackupDir:                 envString("JURIONA_BACKUP_DIR", "./data/backups"),
		OpenAPIDocURL:             envString("JURIONA_OPENAPI_DOC_URL", "/openapi.yaml"),
		AccessTokenTTL:            accessTTL,
		RefreshTokenTTL:           refreshTTL,
		InvitationTTL:             invitationTTL,
		MaxUploadBytes:            maxUploadBytes,
		MaxMailAttachmentBytes:    attachmentLimit,
		MaxMailMessageBytes:       messageLimit,
		CORSOrigins:               splitCSV(envString("JURIONA_CORS_ORIGINS", "*")),
		DeepSeekBaseURL:           envString("DEEPSEEK_BASE_URL", "https://api.deepseek.com"),
		DeepSeekModel:             envString("DEEPSEEK_MODEL", "deepseek-flash"),
		EncryptionKey:             envSecret("JURIONA_ENCRYPTION_KEY", "JURIONA_ENCRYPTION_KEY_FILE"),
		SecretManagerMode:         secretManagerMode,
		VaultAddress:              os.Getenv("VAULT_ADDR"),
		VaultToken:                os.Getenv("VAULT_TOKEN"),
		VaultTransitKey:           envString("VAULT_TRANSIT_KEY", "juriona"),
		VaultNamespace:            os.Getenv("VAULT_NAMESPACE"),
		Environment:               environment,
		InitialLawyerEmail:        envString("JURIONA_INITIAL_LAWYER_EMAIL", "lawyer@juriona.local"),
		InitialLawyerPasswordFile: envString("JURIONA_INITIAL_LAWYER_PASSWORD_FILE", "./data/initial-lawyer.secret"),
		FLKEnabled:                flkEnabled,
		SpugMailTemplateCode:      spugMailTemplateCode,
	}, nil
}

// ResolveDatabaseURL applies the optional password-file override used by
// Compose secret initialization and by other non-HTTP commands.
func ResolveDatabaseURL(databaseURL string) (string, error) {
	if strings.TrimSpace(databaseURL) == "" {
		return "", fmt.Errorf("JURIONA_DATABASE_URL is required")
	}
	return databaseURLWithPassword(databaseURL)
}

func databaseURLWithPassword(databaseURL string) (string, error) {
	passwordFile := strings.TrimSpace(os.Getenv("JURIONA_DATABASE_PASSWORD_FILE"))
	if passwordFile == "" {
		return databaseURL, nil
	}
	parsed, err := url.Parse(databaseURL)
	if err != nil {
		return "", fmt.Errorf("invalid JURIONA_DATABASE_URL: %w", err)
	}
	if parsed.User == nil {
		return "", fmt.Errorf("JURIONA_DATABASE_URL must include a database user")
	}
	if _, hasPassword := parsed.User.Password(); hasPassword {
		return databaseURL, nil
	}
	password, err := os.ReadFile(passwordFile)
	if err != nil {
		return "", fmt.Errorf("read JURIONA_DATABASE_PASSWORD_FILE: %w", err)
	}
	parsed.User = url.UserPassword(parsed.User.Username(), strings.TrimSpace(string(password)))
	return parsed.String(), nil
}

func envSecret(valueKey, fileKey string) string {
	if value := os.Getenv(valueKey); value != "" {
		return value
	}
	file := strings.TrimSpace(os.Getenv(fileKey))
	if file == "" {
		return ""
	}
	value, err := os.ReadFile(file)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(value))
}

func envString(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func envInt64(key string, fallback int64) (int64, error) {
	value := os.Getenv(key)
	if value == "" {
		return fallback, nil
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%s must be a positive integer", key)
	}
	return n, nil
}

func envDuration(key string, fallback time.Duration) (time.Duration, error) {
	value := os.Getenv(key)
	if value == "" {
		return fallback, nil
	}
	duration, err := time.ParseDuration(value)
	if err != nil || duration <= 0 {
		return 0, fmt.Errorf("%s must be a positive duration", key)
	}
	return duration, nil
}

func splitCSV(value string) []string {
	var result []string
	for _, item := range split(value, ',') {
		if item != "" {
			result = append(result, item)
		}
	}
	return result
}

func split(value string, separator rune) []string {
	var result []string
	start := 0
	for index, character := range value {
		if character == separator {
			result = append(result, trimSpace(value[start:index]))
			start = index + 1
		}
	}
	result = append(result, trimSpace(value[start:]))
	return result
}

func trimSpace(value string) string {
	start, end := 0, len(value)
	for start < end && value[start] <= ' ' {
		start++
	}
	for end > start && value[end-1] <= ' ' {
		end--
	}
	return value[start:end]
}
