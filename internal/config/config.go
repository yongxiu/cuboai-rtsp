package config

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Config is the root YAML configuration for cuboai-rtsp.
type Config struct {
	RTSP    RTSPConfig     `yaml:"rtsp"`
	Cameras []CameraConfig `yaml:"cameras"`
}

// RTSPConfig configures the embedded RTSP server.
type RTSPConfig struct {
	Listen          string `yaml:"listen"`           // e.g. ":8554"
	UDPRTPAddress   string `yaml:"udp_rtp_address"`  // optional, e.g. ":8000" (empty = TCP interleaved only)
	UDPRTCPAddress  string `yaml:"udp_rtcp_address"` // optional, e.g. ":8001"
	Username        string `yaml:"username,omitempty"`
	Password        string `yaml:"password,omitempty"`
	Verbose         bool   `yaml:"verbose,omitempty"`
	VerboseInterval string `yaml:"verbose_interval,omitempty"`
}

// CameraConfig defines one CuboAI camera's LAN TUTK credentials and streaming options.
type CameraConfig struct {
	Name               string `yaml:"name"`
	UID                string `yaml:"uid"`
	Account            string `yaml:"account"`
	Password           string `yaml:"password"`
	CameraIP           string `yaml:"camera_ip"`
	AlwaysOn           bool   `yaml:"always_on"`
	IdleTimeout        string `yaml:"idle_timeout,omitempty"`
	CleanGOP           *bool  `yaml:"clean_gop,omitempty"`
	Audio              *bool  `yaml:"audio,omitempty"`
	Backchannel        *bool  `yaml:"backchannel,omitempty"`
	StallTimeout       string `yaml:"stall_timeout,omitempty"`
	OutputStallTimeout string `yaml:"output_stall_timeout,omitempty"`
	DesyncReconnect    string `yaml:"desync_reconnect,omitempty"`
}

// LoadFile reads a YAML configuration file.
func LoadFile(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg Config
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	return &cfg, nil
}

// SaveFile writes the configuration as YAML (0600 permissions because it contains camera passwords).
func SaveFile(path string, cfg *Config) error {
	raw, err := yaml.Marshal(cfg)
	if err != nil {
		return err
	}
	return os.WriteFile(path, raw, 0600)
}

// ParseDuration parses a Go duration string or returns fallback when empty.
func ParseDuration(s string, fallback time.Duration) (time.Duration, error) {
	if strings.TrimSpace(s) == "" {
		return fallback, nil
	}
	return time.ParseDuration(s)
}

// BoolOr returns *p if non-nil, else def.
func BoolOr(p *bool, def bool) bool {
	if p == nil {
		return def
	}
	return *p
}

var nonSlugRe = regexp.MustCompile(`[^a-z0-9_-]+`)

// SanitizePathName converts a baby/camera display name into a clean RTSP URL slug.
func SanitizePathName(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	s = strings.ReplaceAll(s, " ", "_")
	s = nonSlugRe.ReplaceAllString(s, "")
	if s == "" {
		return "cubo"
	}
	return s
}
