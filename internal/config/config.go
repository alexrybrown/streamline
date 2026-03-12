package config

import "os"

// Config holds service configuration loaded from environment variables.
type Config struct {
	KafkaBrokers string
	MongoURI     string
	MongoDBName  string
	ServicePort  string
	RTMPBaseURL  string
	PackagerURL  string
	InputPath    string
}

// Load reads configuration from environment variables with defaults.
func Load() Config {
	return Config{
		KafkaBrokers: getEnv("KAFKA_BROKERS", "localhost:9092"),
		MongoURI:     getEnv("MONGO_URI", "mongodb://localhost:27018"),
		MongoDBName:  getEnv("MONGO_DB_NAME", "streamline"),
		ServicePort:  getEnv("SERVICE_PORT", "8080"),
		RTMPBaseURL:  getEnv("RTMP_BASE_URL", "rtmp://localhost:1935/live"),
		PackagerURL:  getEnv("PACKAGER_URL", "http://localhost:8082"),
		InputPath:    getEnv("INPUT_PATH", "assets/bbb.mp4"),
	}
}

func getEnv(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}
