package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"os"
	"strings"

	"github.com/gliderlabs/ssh"
	"golang.org/x/crypto/bcrypt"
	gossh "golang.org/x/crypto/ssh"
	"gopkg.in/yaml.v3"
)

func generateHostKey(path string) error {
	// Generate RSA key
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return err
	}

	// Encode private key
	privateKeyPEM := &pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(privateKey),
	}

	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer file.Close()

	return pem.Encode(file, privateKeyPEM)
}

// UserAuth handles password authentication against bcrypt hashes.
type UserAuth struct {
	users map[string]string // username -> bcrypt password hash
}

type usersFile struct {
	Users []struct {
		Username     string `yaml:"username"`
		PasswordHash string `yaml:"password_hash"`
	} `yaml:"users"`
}

// dummyHash is compared against when the user does not exist, so that a
// login for an unknown user takes as long as one for a known user.
var dummyHash, _ = bcrypt.GenerateFromPassword([]byte("ssh-notes-dummy-password"), bcrypt.DefaultCost)

func NewUserAuth() *UserAuth {
	return &UserAuth{
		users: make(map[string]string),
	}
}

// LoadUsers loads users from a YAML (or JSON) file of the form:
//
//	users:
//	  - username: alice
//	    password_hash: $2a$10$...
//
// Generate hashes with: ssh-notes-server hash-password
func (ua *UserAuth) LoadUsers(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var f usersFile
	if err := yaml.Unmarshal(data, &f); err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}
	for _, u := range f.Users {
		if u.Username == "" || u.PasswordHash == "" {
			return fmt.Errorf("%s: every user needs a username and password_hash", path)
		}
		if _, err := bcrypt.Cost([]byte(u.PasswordHash)); err != nil {
			return fmt.Errorf("%s: password_hash for %q is not a bcrypt hash", path, u.Username)
		}
		ua.users[u.Username] = u.PasswordHash
	}
	return nil
}

// Count returns how many users are loaded.
func (ua *UserAuth) Count() int {
	return len(ua.users)
}

// VerifyPassword checks the password against the user's bcrypt hash.
func (ua *UserAuth) VerifyPassword(username, password string) bool {
	hash, ok := ua.users[username]
	if !ok {
		bcrypt.CompareHashAndPassword(dummyHash, []byte(password))
		return false
	}
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil
}

// authorizedKeysPath expands %u in the configured path to the username, so
// each user can have their own file (e.g. /etc/ssh-notes/authorized_keys/%u).
// Usernames are validated to [A-Za-z0-9_-] before this is called.
func authorizedKeysPath(pattern, username string) string {
	return strings.ReplaceAll(pattern, "%u", username)
}

// keyAuthorized reports whether key appears in the OpenSSH authorized_keys
// file at path. A missing file means no keys are authorized.
func keyAuthorized(path string, key ssh.PublicKey) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		allowed, _, _, _, err := gossh.ParseAuthorizedKey([]byte(line))
		if err != nil {
			continue
		}
		if ssh.KeysEqual(allowed, key) {
			return true
		}
	}
	return false
}

// hashPasswordCommand reads a password from stdin and prints its bcrypt hash,
// for use in the users file.
func hashPasswordCommand() {
	fmt.Fprint(os.Stderr, "Password: ")
	reader := bufio.NewReader(os.Stdin)
	password, err := reader.ReadString('\n')
	if err != nil && password == "" {
		fmt.Fprintf(os.Stderr, "Error reading password: %v\n", err)
		os.Exit(1)
	}
	password = strings.TrimRight(password, "\r\n")
	if len(password) < 8 {
		fmt.Fprintln(os.Stderr, "Error: password must be at least 8 characters")
		os.Exit(1)
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error hashing password: %v\n", err)
		os.Exit(1)
	}
	fmt.Println(string(hash))
}
