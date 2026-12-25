// Package config handles client startup configuration validation.
package config

import (
	"errors"
	"flag"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"time"
)

// Config holds validated client configuration.
type Config struct {
	ServerURL         string
	SPIFFEEnabled     bool
	WorkloadSocket    string
	ServerSPIFFEID    string
	OutputDir         string
	OutputFormat      string // "parquet" or "csv"
	ParquetRotate     time.Duration
	CollectorInterval time.Duration
	SnapshotListen    string
	ReaderSPIFFEIDs   []string
	Args              []string // positional arguments remaining after flag parsing
}

// Load parses flags and environment variables, validates, and returns a Config.
func Load(args []string) (*Config, error) {
	fs := flag.NewFlagSet("client", flag.ContinueOnError)

	server := fs.String("server", "", "Port server base URL (overrides PORT_SERVER_URL)")
	spiffeFlag := fs.String("spiffe", "", "Enable SPIFFE/mTLS: true|false (overrides PORT_SPIFFE_ENABLED)")
	serverID := fs.String("server-id", "", "Expected server SPIFFE ID (overrides PORT_SERVER_SPIFFE_ID)")
	formatFlag := fs.String("format", "", "Collector output format: parquet|csv (overrides PORT_OUTPUT_FORMAT)")
	outputDirFlag := fs.String("output-dir", "", "Collector output directory (overrides PORT_OUTPUT_DIR)")
	rotateFlag := fs.String("rotate", "", "Parquet rotation interval (overrides PORT_PARQUET_ROTATE)")

	// Support flags both before and after the leading subcommand:
	//   client --format csv collect
	//   client collect --format csv
	var flagArgs, posArgs []string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		posArgs = append(posArgs, args[0])
		flagArgs = args[1:]
	} else {
		flagArgs = args
	}
	if err := fs.Parse(flagArgs); err != nil {
		return nil, fmt.Errorf("parsing flags: %w", err)
	}
	posArgs = append(posArgs, fs.Args()...)

	cfg := &Config{Args: posArgs}

	// Server URL
	if *server != "" {
		cfg.ServerURL = *server
	} else {
		cfg.ServerURL = os.Getenv("PORT_SERVER_URL")
	}

	// SPIFFE mode: default true
	cfg.SPIFFEEnabled = true
	if v := os.Getenv("PORT_SPIFFE_ENABLED"); v != "" {
		cfg.SPIFFEEnabled = parseBool(v)
	}
	if *spiffeFlag != "" {
		cfg.SPIFFEEnabled = parseBool(*spiffeFlag)
	}

	cfg.WorkloadSocket = os.Getenv("SPIFFE_ENDPOINT_SOCKET")

	if *serverID != "" {
		cfg.ServerSPIFFEID = *serverID
	} else {
		cfg.ServerSPIFFEID = os.Getenv("PORT_SERVER_SPIFFE_ID")
	}

	// Output directory: flag > PORT_OUTPUT_DIR > PORT_CSV_DIR > PORT_COLLECTOR_OUTPUT_DIR > default
	switch {
	case *outputDirFlag != "":
		cfg.OutputDir = *outputDirFlag
	case os.Getenv("PORT_OUTPUT_DIR") != "":
		cfg.OutputDir = os.Getenv("PORT_OUTPUT_DIR")
	case os.Getenv("PORT_CSV_DIR") != "":
		cfg.OutputDir = os.Getenv("PORT_CSV_DIR")
	case os.Getenv("PORT_COLLECTOR_OUTPUT_DIR") != "":
		cfg.OutputDir = os.Getenv("PORT_COLLECTOR_OUTPUT_DIR")
	default:
		cfg.OutputDir = "collector-output"
	}

	// Output format: default parquet
	cfg.OutputFormat = "parquet"
	if v := os.Getenv("PORT_OUTPUT_FORMAT"); v != "" {
		cfg.OutputFormat = strings.ToLower(strings.TrimSpace(v))
	}
	if *formatFlag != "" {
		cfg.OutputFormat = strings.ToLower(strings.TrimSpace(*formatFlag))
	}

	// Parquet rotation: default 15m
	cfg.ParquetRotate = 15 * time.Minute
	rotateRaw := os.Getenv("PORT_PARQUET_ROTATE")
	if *rotateFlag != "" {
		rotateRaw = *rotateFlag
	}
	if rotateRaw != "" {
		d, err := time.ParseDuration(rotateRaw)
		if err != nil {
			return nil, fmt.Errorf("invalid PORT_PARQUET_ROTATE: %w", err)
		}
		cfg.ParquetRotate = d
	}

	cfg.CollectorInterval = 30 * time.Second
	if v := os.Getenv("PORT_COLLECTOR_INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return nil, fmt.Errorf("invalid PORT_COLLECTOR_INTERVAL: %w", err)
		}
		cfg.CollectorInterval = d
	}

	cfg.SnapshotListen = os.Getenv("PORT_SNAPSHOT_LISTEN")
	if cfg.SnapshotListen == "" {
		cfg.SnapshotListen = "127.0.0.1:8081"
	}

	if v := os.Getenv("PORT_LOCAL_READER_SPIFFE_IDS"); v != "" {
		for id := range strings.SplitSeq(v, ",") {
			if id = strings.TrimSpace(id); id != "" {
				cfg.ReaderSPIFFEIDs = append(cfg.ReaderSPIFFEIDs, id)
			}
		}
	}

	return cfg, cfg.validate()
}

func (c *Config) validate() error {
	var errs []string

	if c.ServerURL == "" {
		errs = append(errs, "PORT_SERVER_URL (or --server) is required")
	} else {
		u, err := url.Parse(c.ServerURL)
		if err != nil {
			errs = append(errs, fmt.Sprintf("invalid server URL %q: %v", c.ServerURL, err))
		} else {
			if c.SPIFFEEnabled && u.Scheme != "https" {
				errs = append(errs, "SPIFFE mode requires an https:// server URL")
			}
			if !c.SPIFFEEnabled && u.Scheme == "https" {
				errs = append(errs, "SPIFFE-off mode must use http:// (not https://)")
			}
			if !c.SPIFFEEnabled {
				// Reject non-loopback targets in SPIFFE-off mode
				host := u.Hostname()
				if host != "localhost" && host != "127.0.0.1" && host != "::1" {
					ip := net.ParseIP(host)
					if ip == nil || !ip.IsLoopback() {
						errs = append(errs, "SPIFFE-off mode may only target loopback addresses")
					}
				}
			}
		}
	}

	if c.SPIFFEEnabled {
		if c.WorkloadSocket == "" {
			errs = append(errs, "SPIFFE_ENDPOINT_SOCKET is required when SPIFFE is enabled")
		}
		if c.ServerSPIFFEID == "" {
			errs = append(errs, "PORT_SERVER_SPIFFE_ID (or --server-id) is required when SPIFFE is enabled")
		}
	}

	if c.OutputFormat != "parquet" && c.OutputFormat != "csv" {
		errs = append(errs, fmt.Sprintf("invalid output format %q: must be parquet or csv", c.OutputFormat))
	}

	if c.ParquetRotate <= 0 {
		errs = append(errs, "PORT_PARQUET_ROTATE (or --rotate) must be positive")
	}

	if c.CollectorInterval <= 0 {
		errs = append(errs, "PORT_COLLECTOR_INTERVAL must be positive")
	}

	// Snapshot listener must always be loopback
	host, port, err := net.SplitHostPort(c.SnapshotListen)
	if err != nil || port == "" {
		errs = append(errs, fmt.Sprintf("invalid PORT_SNAPSHOT_LISTEN %q", c.SnapshotListen))
	} else {
		ip := net.ParseIP(host)
		if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			errs = append(errs, "PORT_SNAPSHOT_LISTEN must be a loopback address")
		}
	}

	if len(errs) > 0 {
		return errors.New("client configuration errors:\n  " + strings.Join(errs, "\n  "))
	}
	return nil
}

func parseBool(s string) bool {
	return strings.EqualFold(s, "true") || s == "1"
}
