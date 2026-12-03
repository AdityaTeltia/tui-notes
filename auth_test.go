package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/gliderlabs/ssh"
	"github.com/ssh-notes/terminal-notes/config"
	"golang.org/x/crypto/bcrypt"
	gossh "golang.org/x/crypto/ssh"
)

func writeUsers(t *testing.T, dir, user, password string) string {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "users.yaml")
	data := "users:\n  - username: " + user + "\n    password_hash: \"" + string(hash) + "\"\n"
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func newSigner(t *testing.T) gossh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := gossh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// startServer runs a real SSH server with the given config and returns its address.
func startServer(t *testing.T, cfg *config.Config) string {
	t.Helper()
	srv := &ssh.Server{Handler: func(s ssh.Session) { s.Write([]byte("ok\n")) }}
	if err := setupAuth(srv, cfg); err != nil {
		t.Fatalf("setupAuth: %v", err)
	}
	srv.AddHostKey(newSigner(t))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return ln.Addr().String()
}

func canLogin(addr, user string, auth gossh.AuthMethod) bool {
	c, err := gossh.Dial("tcp", addr, &gossh.ClientConfig{
		User:            user,
		Auth:            []gossh.AuthMethod{auth},
		HostKeyCallback: gossh.InsecureIgnoreHostKey(), // test server with a throwaway host key
	})
	if err != nil {
		return false
	}
	c.Close()
	return true
}

func TestPasswordAuth(t *testing.T) {
	dir := t.TempDir()
	cfg := config.DefaultConfig
	cfg.Security.AuthMode = "password"
	cfg.Security.PasswordFile = writeUsers(t, dir, "alice", "correct horse")
	addr := startServer(t, &cfg)

	if !canLogin(addr, "alice", gossh.Password("correct horse")) {
		t.Error("alice with the right password was rejected")
	}
	if canLogin(addr, "alice", gossh.Password("wrong")) {
		t.Error("alice with a wrong password was accepted")
	}
	if canLogin(addr, "bob", gossh.Password("correct horse")) {
		t.Error("unknown user bob was accepted")
	}
	if canLogin(addr, "alice", gossh.PublicKeys(newSigner(t))) {
		t.Error("public key accepted in password-only mode")
	}
}

func TestKeyAuth(t *testing.T) {
	dir := t.TempDir()
	alice, other := newSigner(t), newSigner(t)
	keysDir := filepath.Join(dir, "authorized_keys")
	os.MkdirAll(keysDir, 0700)
	line := gossh.MarshalAuthorizedKey(alice.PublicKey())
	if err := os.WriteFile(filepath.Join(keysDir, "alice"), append([]byte("# comment\n"), line...), 0600); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig
	cfg.Security.AuthMode = "key"
	cfg.Security.AuthorizedKeysFile = filepath.Join(keysDir, "%u")
	addr := startServer(t, &cfg)

	if !canLogin(addr, "alice", gossh.PublicKeys(alice)) {
		t.Error("alice's key was rejected")
	}
	if canLogin(addr, "alice", gossh.PublicKeys(other)) {
		t.Error("an unlisted key was accepted for alice")
	}
	if canLogin(addr, "bob", gossh.PublicKeys(alice)) {
		t.Error("alice's key was accepted for bob")
	}
	if canLogin(addr, "alice", gossh.Password("anything")) {
		t.Error("password accepted in key-only mode")
	}
}

func TestSetupAuthFailsClosed(t *testing.T) {
	cases := map[string]func(*config.Config){
		"password without file": func(c *config.Config) { c.Security.AuthMode = "password" },
		"key without file":      func(c *config.Config) { c.Security.AuthMode = "key" },
		"both without files":    func(c *config.Config) { c.Security.AuthMode = "both" },
		"none without flag":     func(c *config.Config) { c.Security.AuthMode = "none" },
		"unknown mode":          func(c *config.Config) { c.Security.AuthMode = "nobody" },
		"missing password file": func(c *config.Config) {
			c.Security.AuthMode = "password"
			c.Security.PasswordFile = "/nonexistent/users.yaml"
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := config.DefaultConfig
			cfg.Security.PasswordFile, cfg.Security.AuthorizedKeysFile = "", ""
			mutate(&cfg)
			if err := setupAuth(&ssh.Server{}, &cfg); err == nil {
				t.Error("expected an error, got nil")
			}
		})
	}
}

func TestLoadUsersRejectsPlaintext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "users.yaml")
	os.WriteFile(path, []byte("users:\n  - username: alice\n    password_hash: hunter2\n"), 0600)
	if err := NewUserAuth().LoadUsers(path); err == nil {
		t.Error("a non-bcrypt password_hash was accepted")
	}
}
