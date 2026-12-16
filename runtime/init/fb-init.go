// Linux entrypoint and HTTP health check for the optional shell-free image.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	config     = "/config/settings.json"
	executable = "/bin/filebrowser"
)

// Never truncate or replace an existing configuration.
func seed(defaults, target string) error {
	if info, err := os.Stat(target); err == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("expected a regular file at %s", target)
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	data, err := os.ReadFile(defaults)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err = errors.Join(err, f.Close()); err != nil {
		_ = os.Remove(target)
	}
	return err
}

func appArgs(args []string) []string {
	for _, a := range args {
		if a == "--" {
			break
		}
		if a == "--config" || strings.HasPrefix(a, "--config=") || strings.HasPrefix(a, "-c") {
			return args
		}
	}
	return append([]string{"--config=" + config}, args...)
}

func env(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func endpoint(file string) (string, error) {
	var cfg struct {
		Address, BaseURL, Cert, Key string
		Port                        json.Number // File Browser accepts a JSON number or a decimal string.
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return "", err
	}
	address := strings.Trim(env("FB_ADDRESS", cfg.Address), "[]")
	switch address {
	case "", "0.0.0.0":
		address = "127.0.0.1"
	case "::":
		address = "::1"
	}
	port := env("FB_PORT", cfg.Port.String())
	if port == "" {
		port = "80"
	}
	if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
		return "", errors.New("invalid health check port")
	}
	scheme := "http"
	if env("FB_CERT", cfg.Cert) != "" && env("FB_KEY", cfg.Key) != "" {
		scheme = "https"
	}
	prefix := strings.Trim(env("FB_BASE_URL", cfg.BaseURL), "/")
	u := url.URL{Scheme: scheme, Host: net.JoinHostPort(address, port), Path: "/" + prefix}
	return u.JoinPath("health").String(), nil
}

func health(file string) error {
	target, err := endpoint(file)
	if err != nil {
		return err
	}
	client := http.Client{
		Timeout:       2 * time.Second,
		Transport:     &http.Transport{Proxy: nil},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Get(target)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var reply struct{ Status string }
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 1024)).Decode(&reply) != nil || reply.Status != "OK" {
		return fmt.Errorf("unexpected File Browser health response (%s)", resp.Status)
	}
	return nil
}

func run(args []string) error {
	if len(args) > 0 && args[0] == "health" {
		switch len(args) {
		case 1:
			return health(config)
		case 2:
			return health(args[1])
		default:
			return errors.New("usage: fb-init health [settings.json]")
		}
	}
	if err := seed("/defaults/settings.json", config); err != nil {
		return err
	}
	return syscall.Exec(executable, append([]string{executable}, appArgs(args)...), os.Environ())
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "fb-init:", err)
		os.Exit(1)
	}
}
