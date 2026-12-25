// Package config handles server startup configuration validation.
package config

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"math"
	"net"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config holds validated server configuration.
type Config struct {
	Listen         string // e.g. "127.0.0.1:8443"
	SPIFFEEnabled  bool
	WorkloadSocket string // SPIFFE_ENDPOINT_SOCKET
	AuthPolicyPath string // path to authorization-policy.json

	Simulate     bool
	SimSeed      uint64
	SimTimeScale float64
	SimStart     time.Time
}

// Load parses flags and environment, validates, and returns a Config.
// Explicit flags take precedence over environment variables.
func Load(args []string) (*Config, error) {
	fs := flag.NewFlagSet("server", flag.ContinueOnError)

	listen := fs.String("listen", "", "Listen address (overrides PORT_SERVER_LISTEN)")
	spiffeFlag := fs.String("spiffe", "", "Enable SPIFFE/mTLS: true|false (overrides PORT_SPIFFE_ENABLED)")
	policy := fs.String("policy", "", "Path to authorization policy JSON (overrides PORT_AUTH_POLICY)")
	simulateFlag := fs.String("simulate", "", "Enable live traffic simulation: true|false (overrides PORT_SIM_ENABLED)")
	seedFlag := fs.String("seed", "", "uint64 simulation PRNG seed (overrides PORT_SIM_SEED)")
	timeScaleFlag := fs.String("time-scale", "", "Simulated seconds per real second (overrides PORT_SIM_TIME_SCALE)")
	simStartFlag := fs.String("sim-start", "", "Simulation start time in RFC3339 UTC (overrides PORT_SIM_START)")

	if err := fs.Parse(args); err != nil {
		return nil, fmt.Errorf("parsing flags: %w", err)
	}

	cfg := &Config{}

	// Listen address
	if *listen != "" {
		cfg.Listen = *listen
	} else if v := os.Getenv("PORT_SERVER_LISTEN"); v != "" {
		cfg.Listen = v
	} else {
		cfg.Listen = "127.0.0.1:8443"
	}

	// SPIFFE mode: default true; flag wins over env
	cfg.SPIFFEEnabled = true
	if v := os.Getenv("PORT_SPIFFE_ENABLED"); v != "" {
		cfg.SPIFFEEnabled = parseBool(v)
	}
	if *spiffeFlag != "" {
		cfg.SPIFFEEnabled = parseBool(*spiffeFlag)
	}

	// Workload API socket
	cfg.WorkloadSocket = os.Getenv("SPIFFE_ENDPOINT_SOCKET")

	// Auth policy
	if *policy != "" {
		cfg.AuthPolicyPath = *policy
	} else {
		cfg.AuthPolicyPath = os.Getenv("PORT_AUTH_POLICY")
	}

	// Simulation mode: default true; flag wins over env
	cfg.Simulate = true
	if v := os.Getenv("PORT_SIM_ENABLED"); v != "" {
		cfg.Simulate = parseBool(v)
	}
	if *simulateFlag != "" {
		cfg.Simulate = parseBool(*simulateFlag)
	}

	// Simulation seed (uint64); crypto/rand when unset
	seedRaw := os.Getenv("PORT_SIM_SEED")
	if *seedFlag != "" {
		seedRaw = *seedFlag
	}
	if seedRaw != "" {
		seed, err := strconv.ParseUint(seedRaw, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid simulation seed %q: %w", seedRaw, err)
		}
		cfg.SimSeed = seed
	} else {
		seed, err := randomSeed()
		if err != nil {
			return nil, fmt.Errorf("generating simulation seed: %w", err)
		}
		cfg.SimSeed = seed
	}

	// Simulation time scale (default 60)
	cfg.SimTimeScale = 60
	tsRaw := os.Getenv("PORT_SIM_TIME_SCALE")
	if *timeScaleFlag != "" {
		tsRaw = *timeScaleFlag
	}
	if tsRaw != "" {
		ts, err := strconv.ParseFloat(tsRaw, 64)
		if err != nil || math.IsNaN(ts) || math.IsInf(ts, 0) || ts <= 0 {
			return nil, fmt.Errorf("invalid simulation time scale %q: must be a positive finite number", tsRaw)
		}
		cfg.SimTimeScale = ts
	}

	// Simulation start (default current minute UTC)
	startRaw := os.Getenv("PORT_SIM_START")
	if *simStartFlag != "" {
		startRaw = *simStartFlag
	}
	if startRaw != "" {
		t, err := time.Parse(time.RFC3339, startRaw)
		if err != nil {
			return nil, fmt.Errorf("invalid simulation start time %q: must be RFC3339", startRaw)
		}
		cfg.SimStart = t.UTC()
	} else {
		cfg.SimStart = time.Now().UTC().Truncate(time.Minute)
	}

	return cfg, cfg.validate()
}

func randomSeed() (uint64, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint64(b[:]), nil
}

func (c *Config) validate() error {
	var errs []string

	// Validate listen address
	host, port, err := net.SplitHostPort(c.Listen)
	if err != nil {
		errs = append(errs, fmt.Sprintf("invalid listen address %q: %v", c.Listen, err))
	} else if port == "" {
		errs = append(errs, "listen address must include a port")
	} else if c.isNonLoopback(host) && !c.SPIFFEEnabled {
		errs = append(errs, "SPIFFE-off mode requires a loopback listen address (127.x.x.x or ::1)")
	}

	// SPIFFE-on requirements
	if c.SPIFFEEnabled {
		if c.WorkloadSocket == "" {
			errs = append(errs, "SPIFFE_ENDPOINT_SOCKET is required when SPIFFE is enabled")
		}
		if c.AuthPolicyPath == "" {
			errs = append(errs, "PORT_AUTH_POLICY (or --policy) is required when SPIFFE is enabled")
		}
	}

	if len(errs) > 0 {
		return errors.New("server configuration errors:\n  " + strings.Join(errs, "\n  "))
	}
	return nil
}

func (c *Config) isNonLoopback(host string) bool {
	if host == "localhost" {
		return false
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return true // unknown — treat as non-loopback
	}
	return !ip.IsLoopback()
}

func parseBool(s string) bool {
	return strings.EqualFold(s, "true") || s == "1"
}
