package appconf

import "time"

// Config holds all the configuration settings for our Application.
// For now, the only configuration settings will be the network port that we want the
// server to listen on, and the name of the current operating environment for the
// Application (development, staging, production, etc.). We will read in these
// configuration settings from command-line flags when the Application starts.
type Config struct {
	Role              string
	Port              int
	Host              string
	Env               Environment
	ApiKeys           []string
	ProtectedApiKeys  []string
	ExemptApiKeys     []string
	RateLimit         int           // Requests per second across the entire service (global shared bucket; exempt keys bypass it)
	MaxInFlight       int           // Maximum concurrent API requests; 0 disables admission control
	MaxQueuedRequests int           // Maximum API requests waiting for an in-flight slot
	QueueTimeout      time.Duration // Maximum wait for an in-flight slot before shedding with 503
	LogLevel          string
	LogFormat         string
	TLSCertPath       string
	TLSKeyPath        string
}

// Role constants representing the horizontal scaling mode of the application.
const (
	RoleAll      = "all"
	RoleIngester = "ingester"
	RoleServer   = "server"
)

// Environment is an enumerated type representing various stages or configurations in the system's lifecycle.
type Environment int

// Environment constants
const (
	Development Environment = iota // 0
	Test                           // 1
	Production                     // 2
)

func EnvFlagToEnvironment(envFlag string) Environment {
	switch envFlag {
	case "development":
		return Development
	case "test":
		return Test
	case "production":
		return Production
	default:
		return Development
	}
}
