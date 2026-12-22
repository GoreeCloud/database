// Package engine opens guarded connections to one operator-owned PostgreSQL
// engine. It accepts no connection string from a caller and fails closed.
package engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// SyntheticDevelopment is the only environment this development build accepts.
// Another value must wait for a qualified GoreeCloud Identity contract.
const SyntheticDevelopment = "synthetic-development"

const maxConfigBytes = 16 << 10

// Config is the operator-owned engine definition, read from a private file.
type Config struct {
	Environment  string `json:"environment"`
	Host         string `json:"host"`
	Port         uint16 `json:"port"`
	User         string `json:"user"`
	PasswordFile string `json:"password_file"`

	password string
}

// LoadConfig reads a private engine definition and its password file.
func LoadConfig(path string) (Config, error) {
	raw, err := ReadPrivate(path)
	if err != nil {
		return Config{}, fmt.Errorf("engine configuration: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var c Config
	if err := decoder.Decode(&c); err != nil {
		return Config{}, errors.New("engine configuration: invalid or unknown JSON field")
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return Config{}, errors.New("engine configuration: unexpected trailing data")
	}
	if err := c.validate(); err != nil {
		return Config{}, fmt.Errorf("engine configuration: %w", err)
	}
	secret, err := ReadPrivate(c.PasswordFile)
	if err != nil {
		return Config{}, fmt.Errorf("engine password: %w", err)
	}
	c.password = strings.TrimRight(string(secret), "\r\n")
	if c.password == "" {
		return Config{}, errors.New("engine password: file is empty")
	}
	return c, nil
}

func (c Config) validate() error {
	if c.Environment != SyntheticDevelopment {
		return fmt.Errorf("environment must be %q; no other environment is qualified", SyntheticDevelopment)
	}
	if c.Port == 0 || c.User == "" {
		return errors.New("port and user are required")
	}
	if !filepath.IsAbs(c.PasswordFile) {
		return errors.New("password_file must be an absolute path")
	}
	if filepath.IsAbs(c.Host) {
		return nil // Unix socket directory.
	}
	// Host names are refused because resolution could leave this machine.
	if addr, err := netip.ParseAddr(c.Host); err != nil || !addr.IsLoopback() {
		return errors.New("host must be an absolute socket directory or a loopback address")
	}
	return nil
}

// ReadPrivate refuses links, special files, other owners and shared modes. It
// checks the opened descriptor, so a later swap of the path has no effect.
func ReadPrivate(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, errors.New("cannot open private file")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("file must not be accessible by group or others (use mode 0600)")
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Geteuid() {
		return nil, errors.New("file must be owned by the current user")
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxConfigBytes+1))
	if err != nil {
		return nil, errors.New("cannot read private file")
	}
	if len(raw) > maxConfigBytes {
		return nil, errors.New("file is too large")
	}
	return raw, nil
}
