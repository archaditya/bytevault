package config

import (
	"fmt"
	"strings"

	"github.com/knadh/koanf/parsers/dotenv"
	"github.com/knadh/koanf/providers/env"
	"github.com/knadh/koanf/providers/file"
	"github.com/knadh/koanf/v2"
)

type Config struct {
	Server       ServerConfig       `koanf:"server"`
	Database     DatabaseConfig     `koanf:"db"`
	App          AppConfig          `koanf:"app"`
	Auth         AuthConfig         `koanf:"auth"`
	JWT          JWTConfig          `koanf:"jwt"`
	Storage      StorageConfig      `koanf:"storage"`
	Redis        RedisConfig        `koanf:"redis"`
	Notification NotificationConfig `koanf:"notification"`
	AI           AIConfig           `koanf:"ai"`
	Razorpay     RazorpayConfig     `koanf:"razorpay"`
}

// AuthConfig holds credentials and settings for third-party authentication providers.
type AuthConfig struct {
	GoogleClientID string `koanf:"googleclientid"`
}

// RazorpayConfig holds API keys and webhook secret for Razorpay billing.
type RazorpayConfig struct {
	KeyID         string `koanf:"keyid"`
	KeySecret     string `koanf:"keysecret"`
	WebhookSecret string `koanf:"webhooksecret"`
}

// AIConfig holds credentials for AI image labeling providers.
// All fields are optional — when empty, AI labeling is silently skipped.
type AIConfig struct {
	VisionAPIKey string `koanf:"visionapikey"` // Google Cloud Vision API key
	CFAccountID  string `koanf:"cfaccountid"`  // Cloudflare account ID
	CFAPIToken   string `koanf:"cfapitoken"`   // Cloudflare Workers AI API token
	HFAPIToken   string `koanf:"hfapitoken"`   // HuggingFace Inference API token (NSFW detection)
}

type StorageConfig struct {
	Provider          string `koanf:"provider"` // local, cloudinary, r2
	LocalDir          string `koanf:"localdir"`
	CloudinaryURL     string `koanf:"cloudinaryurl"`
	R2Endpoint        string `koanf:"r2endpoint"`
	R2AccessKeyID     string `koanf:"r2accesskeyid"`
	R2SecretAccessKey string `koanf:"r2secretaccesskey"`
	R2Bucket          string `koanf:"r2bucket"`
}

type RedisConfig struct {
	Host     string `koanf:"host"`
	Port     string `koanf:"port"`
	Password string `koanf:"password"`
	DB       int    `koanf:"db"`
}

func (r RedisConfig) Addr() string {
	host := r.Host
	if host == "" {
		host = "localhost"
	}
	port := r.Port
	if port == "" {
		port = "6379"
	}
	return host + ":" + port
}

type BrevoConfig struct {
	APIKey      string `koanf:"apikey"`
	SenderName  string `koanf:"sendername"`
	SenderEmail string `koanf:"senderemail"`
}

type FirebaseConfig struct {
	CredentialsFile string `koanf:"credentialsfile"`
}

type NotificationConfig struct {
	Brevo    BrevoConfig    `koanf:"brevo"`
	Firebase FirebaseConfig `koanf:"firebase"`
}

type ServerConfig struct {
	FrontendProxySecret       string `koanf:"frontendproxysecret"`
	TrustedProxyCIDRs         string `koanf:"trustedproxycidrs"`
	ClientIPHeader            string `koanf:"clientipheader"`
	Port                      string `koanf:"port"`
	AllowedOrigins            string `koanf:"allowedorigins"`
	EphemeralMaxFileSizeBytes int64  `koanf:"ephemeralmaxfilesizebytes"`
}

type DatabaseConfig struct {
	Host     string `koanf:"host"`
	Port     string `koanf:"port"`
	User     string `koanf:"user"`
	Password string `koanf:"password"`
	Name     string `koanf:"name"`
	SSLMode  string `koanf:"sslmode"`
}

// DSN (Data Source Name) is a METHOD on DatabaseConfig.
func (d DatabaseConfig) DSN() string {
	return fmt.Sprintf(
		"postgres://%s:%s@%s:%s/%s?sslmode=%s",
		d.User, d.Password, d.Host, d.Port, d.Name, d.SSLMode,
	)
}

type AppConfig struct {
	Env string `koanf:"env"`
}

type JWTConfig struct {
	Secret        string `koanf:"secret"`
	AccessExpiry  string `koanf:"accessexpiry"`
	RefreshExpiry string `koanf:"refreshexpiry"`
}

// Load reads configuration from .env file and environment variables.
func Load() (*Config, error) {
	k := koanf.New(".")

	// Custom key transformer: binds nested prefixes correctly
	// e.g., NOTIFICATION_BREVO_APIKEY -> notification.brevo.apikey
	//       STORAGE_R2_ENDPOINT -> storage.r2endpoint
	transformKey := func(s string) string {
		s = strings.ToLower(s)
		if strings.HasPrefix(s, "notification_brevo_") {
			return "notification.brevo." + strings.Replace(s[len("notification_brevo_"):], "_", "", -1)
		}
		if strings.HasPrefix(s, "notification_firebase_") {
			return "notification.firebase." + strings.Replace(s[len("notification_firebase_"):], "_", "", -1)
		}
		if strings.HasPrefix(s, "ai_") {
			return "ai." + strings.Replace(s[len("ai_"):], "_", "", -1)
		}
		if strings.HasPrefix(s, "auth_") {
			return "auth." + strings.Replace(s[len("auth_"):], "_", "", -1)
		}
		if s == "google_client_id" {
			return "auth.googleclientid"
		}
		if strings.HasPrefix(s, "razorpay_") {
			return "razorpay." + strings.Replace(s[len("razorpay_"):], "_", "", -1)
		}
		parts := strings.SplitN(s, "_", 2)
		if len(parts) == 2 {
			return parts[0] + "." + strings.Replace(parts[1], "_", "", -1)
		}
		return s
	}

	// Step 1: Load from .env file
	if err := k.Load(file.Provider(".env"), dotenv.ParserEnv("", ".", transformKey)); err != nil {
		fmt.Printf("⚠️  No .env file found, using environment variables only: %v\n", err)
	}

	// Step 2: Load from actual environment variables (overrides .env)
	if err := k.Load(env.Provider("", ".", transformKey), nil); err != nil {
		return nil, fmt.Errorf("error loading env variables: %w", err)
	}

	// Step 3: Unmarshal into our typed Config struct
	var cfg Config
	if err := k.Unmarshal("", &cfg); err != nil {
		return nil, fmt.Errorf("error unmarshalling config: %w", err)
	}

	return &cfg, nil
}
