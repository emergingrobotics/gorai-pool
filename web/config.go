package main

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
)

// Config comes from the environment (the unit's EnvironmentFile on the host).
type Config struct {
	Listen       string // POOL_WEB_LISTEN, default 127.0.0.1:8090 (Caddy proxies to it)
	BaseURL      string // POOL_WEB_BASE_URL, e.g. https://pool.emergingrobotics.ai
	Issuer       string // POOL_WEB_COGNITO_ISSUER, https://cognito-idp.<region>.amazonaws.com/<pool id>
	ClientID     string // POOL_WEB_COGNITO_CLIENT_ID
	ClientSecret string // POOL_WEB_COGNITO_CLIENT_SECRET
	Group        string // POOL_WEB_COGNITO_GROUP, default "pool"
	DevUser      string // POOL_WEB_DEV_USER: no Cognito, everyone is this user (http://localhost only)
	NATSURL      string // NATS_URL, default nats://127.0.0.1:4222
	VMURL        string // VM_URL, default http://127.0.0.1:8428
	VMAlertURL   string // VMALERT_URL, default http://127.0.0.1:8880 ("none" = no alert banner)
	RobotDir     string // POOL_WEB_ROBOT_DIR, default /opt/gorai-pool/conf (robot.json and its versions)
	RobotBin     string // POOL_WEB_ROBOT_BIN, default /opt/gorai-pool/gorai-pool ("none" = skip checks: previews)
	RestartCmd   string // POOL_WEB_RESTART_CMD, default "systemctl --no-block restart gorai-pool.service"
	LogCmd       string // POOL_WEB_LOG_CMD, the robot's log as journal JSON ("none": no log)
	ServiceCmd   string // POOL_WEB_SERVICE_CMD, the robot's systemd state ("none": not shown)
	ReadOnly     bool   // POOL_WEB_READONLY=1: a preview that changes nothing
}

func env(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func loadConfig() (*Config, error) {
	c := &Config{
		Listen:       env("POOL_WEB_LISTEN", "127.0.0.1:8090"),
		BaseURL:      strings.TrimSuffix(env("POOL_WEB_BASE_URL", ""), "/"),
		Issuer:       env("POOL_WEB_COGNITO_ISSUER", ""),
		ClientID:     env("POOL_WEB_COGNITO_CLIENT_ID", ""),
		ClientSecret: env("POOL_WEB_COGNITO_CLIENT_SECRET", ""),
		Group:        env("POOL_WEB_COGNITO_GROUP", "pool"),
		DevUser:      env("POOL_WEB_DEV_USER", ""),
		NATSURL:      env("NATS_URL", "nats://127.0.0.1:4222"),
		VMURL:        strings.TrimSuffix(env("VM_URL", "http://127.0.0.1:8428"), "/"),
		VMAlertURL:   strings.TrimSuffix(env("VMALERT_URL", "http://127.0.0.1:8880"), "/"),
		RobotDir:     env("POOL_WEB_ROBOT_DIR", "/opt/gorai-pool/conf"),
		RestartCmd:   env("POOL_WEB_RESTART_CMD", "systemctl --no-block restart gorai-pool.service"),
		LogCmd:       env("POOL_WEB_LOG_CMD", "journalctl -u gorai-pool.service -o json --no-pager"),
		ServiceCmd: env("POOL_WEB_SERVICE_CMD",
			"systemctl show gorai-pool.service --timestamp=unix -p ActiveState,SubState,NRestarts,MainPID,ActiveEnterTimestamp"),
		ReadOnly: env("POOL_WEB_READONLY", "") == "1",
	}
	for _, p := range []*string{&c.LogCmd, &c.ServiceCmd} {
		if *p == "none" {
			*p = ""
		}
	}
	c.RobotBin = env("POOL_WEB_ROBOT_BIN", "/opt/gorai-pool/gorai-pool")
	if c.RobotBin == "none" {
		c.RobotBin = ""
	}
	if c.VMAlertURL == "none" {
		c.VMAlertURL = ""
	}
	return c, c.check()
}

func (c *Config) check() error {
	u, err := url.Parse(c.BaseURL)
	if c.BaseURL == "" || err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.Path != "" {
		return fmt.Errorf("POOL_WEB_BASE_URL must be the site's URL, e.g. https://pool.example.com")
	}
	if _, _, err := net.SplitHostPort(c.Listen); err != nil {
		return fmt.Errorf("POOL_WEB_LISTEN %q: %w", c.Listen, err)
	}
	if c.DevUser != "" {
		// Never on a real site: only for a browser on this machine, and only
		// listening where nothing else can reach it.
		if u.Scheme != "http" || (u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1") {
			return errors.New("POOL_WEB_DEV_USER (no login) works only with POOL_WEB_BASE_URL=http://localhost:<port>")
		}
		host, _, _ := net.SplitHostPort(c.Listen)
		if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return fmt.Errorf("POOL_WEB_DEV_USER (no login) needs POOL_WEB_LISTEN on 127.0.0.1, not %q", c.Listen)
		}
		return nil
	}
	if u.Scheme != "https" {
		return errors.New("POOL_WEB_BASE_URL must be https:// (login cookies are Secure)")
	}
	if c.Issuer == "" || c.ClientID == "" || c.ClientSecret == "" {
		return errors.New("set POOL_WEB_COGNITO_ISSUER, POOL_WEB_COGNITO_CLIENT_ID and POOL_WEB_COGNITO_CLIENT_SECRET")
	}
	return nil
}
