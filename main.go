package main

import (
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/charmbracelet/bubbletea"
	"github.com/gliderlabs/ssh"
	"github.com/ssh-notes/terminal-notes/config"
	"github.com/ssh-notes/terminal-notes/logger"
	"github.com/ssh-notes/terminal-notes/utils"
)

var (
	cfgPath    = flag.String("config", "", "Path to configuration file")
	hostKeyPath = flag.String("hostkey", "", "Path to SSH host key (overrides config)")
	port        = flag.String("port", "", "SSH server port (overrides config)")
	dataDir     = flag.String("data", "", "Data directory (overrides config)")
	version     = flag.Bool("version", false, "Show version information")
	allowNoAuth = flag.Bool("allow-no-auth", false, "Allow auth_mode \"none\" (local testing only: anyone can access every user's notes)")
)

const Version = "1.0.0"

func main() {
	defer utils.RecoverPanic()
	
	// Check if running as CLI command
	if len(os.Args) > 1 && os.Args[1] == "hash-password" {
		hashPasswordCommand()
		return
	}
	if len(os.Args) > 1 && (os.Args[1] == "export" || os.Args[1] == "import") {
		runCLI()
		return
	}

	flag.Parse()

	// Show version
	if *version {
		fmt.Printf("SSH Notes Server v%s\n", Version)
		os.Exit(0)
	}

	// Load configuration
	cfg, err := config.LoadConfig(*cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error loading config: %v\n", err)
		os.Exit(1)
	}

	// Override config with command-line flags
	if *port != "" {
		cfg.Server.Port = *port
	}
	if *dataDir != "" {
		cfg.Server.DataDir = *dataDir
	}
	if *hostKeyPath != "" {
		cfg.Server.HostKey = *hostKeyPath
	}

	// Initialize logger
	if err := logger.Init(cfg.Logging.Level, cfg.Logging.File); err != nil {
		fmt.Fprintf(os.Stderr, "Error initializing logger: %v\n", err)
		os.Exit(1)
	}
	defer logger.Close()

	// Ensure data directory exists
	if err := os.MkdirAll(cfg.Server.DataDir, 0700); err != nil {
		logger.Fatal("Failed to create data directory: %v", err)
	}

	// Load or generate host key
	hostKeyFile := cfg.Server.HostKey
	if _, err := os.Stat(hostKeyFile); os.IsNotExist(err) {
		logger.Info("Generating host key at %s", hostKeyFile)
		if err := generateHostKey(hostKeyFile); err != nil {
			logger.Fatal("Failed to generate host key: %v", err)
		}
	}

	// Setup SSH server
	server := &ssh.Server{
		Addr:    ":" + cfg.Server.Port,
		Handler: handleSSHSession,
	}

	// Configure authentication based on config
	if err := setupAuth(server, cfg); err != nil {
		fmt.Fprintf(os.Stderr, "Authentication setup failed: %v\n", err)
		logger.Fatal("Authentication setup failed: %v", err)
	}

	// Load host key
	if err := server.SetOption(ssh.HostKeyFile(hostKeyFile)); err != nil {
		logger.Fatal("Failed to load host key: %v", err)
	}

	logger.Info("Starting SSH notes server v%s on port %s", Version, cfg.Server.Port)
	logger.Info("Data directory: %s", cfg.Server.DataDir)

	// Handle graceful shutdown
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		<-sigChan
		logger.Info("Shutting down server...")
		server.Close()
		logger.Close()
		os.Exit(0)
	}()

	if err := server.ListenAndServe(); err != nil {
		logger.Fatal("Server error: %v", err)
	}
}

// setupAuth configures authentication. It fails closed: a mode whose
// credentials are missing is an error rather than "accept everyone".
func setupAuth(server *ssh.Server, cfg *config.Config) error {
	switch cfg.Security.AuthMode {
	case "password":
		h, err := setupPasswordAuth(cfg)
		if err != nil {
			return err
		}
		server.PasswordHandler = h
	case "key":
		h, err := setupKeyAuth(cfg)
		if err != nil {
			return err
		}
		server.PublicKeyHandler = h
	case "both":
		ph, err := setupPasswordAuth(cfg)
		if err != nil {
			return err
		}
		kh, err := setupKeyAuth(cfg)
		if err != nil {
			return err
		}
		server.PasswordHandler = ph
		server.PublicKeyHandler = kh
	case "none":
		if !*allowNoAuth {
			return fmt.Errorf(`auth_mode "none" lets anyone read and edit every user's notes; ` +
				`use "password", "key" or "both", or pass -allow-no-auth for local testing only`)
		}
		logger.Warn("Authentication is DISABLED (-allow-no-auth). Anyone can access every user's notes.")
		// With no handlers set, the SSH server accepts clients without authentication.
	default:
		return fmt.Errorf("unknown auth_mode %q (use password, key, both or none)", cfg.Security.AuthMode)
	}
	return nil
}

func setupPasswordAuth(cfg *config.Config) (func(ssh.Context, string) bool, error) {
	if cfg.Security.PasswordFile == "" {
		return nil, fmt.Errorf("password auth needs security.password_file (users with bcrypt hashes; " +
			"generate a hash with: ssh-notes-server hash-password)")
	}
	auth := NewUserAuth()
	if err := auth.LoadUsers(cfg.Security.PasswordFile); err != nil {
		return nil, fmt.Errorf("load password file: %w", err)
	}
	if auth.Count() == 0 {
		return nil, fmt.Errorf("password file %s has no users", cfg.Security.PasswordFile)
	}
	logger.Info("Loaded %d user(s) from %s", auth.Count(), cfg.Security.PasswordFile)

	return func(ctx ssh.Context, password string) bool {
		username := ctx.User()
		if err := utils.ValidateUsername(username); err != nil {
			logger.Warn("Invalid username: %s", username)
			return false
		}
		ok := auth.VerifyPassword(username, password)
		if !ok {
			logger.Warn("Failed password login for %s from %s", username, ctx.RemoteAddr())
		}
		return ok
	}, nil
}

func setupKeyAuth(cfg *config.Config) (func(ssh.Context, ssh.PublicKey) bool, error) {
	pattern := cfg.Security.AuthorizedKeysFile
	if pattern == "" {
		return nil, fmt.Errorf("key auth needs security.authorized_keys_file " +
			"(OpenSSH authorized_keys format; %%u is replaced by the username, e.g. /etc/ssh-notes/authorized_keys/%%u)")
	}
	if !strings.Contains(pattern, "%u") {
		logger.Warn("authorized_keys_file has no %%u: every listed key can log in as ANY username")
	}
	return func(ctx ssh.Context, key ssh.PublicKey) bool {
		username := ctx.User()
		if err := utils.ValidateUsername(username); err != nil {
			logger.Warn("Invalid username: %s", username)
			return false
		}
		ok := keyAuthorized(authorizedKeysPath(pattern, username), key)
		if !ok {
			logger.Warn("Rejected public key for %s from %s", username, ctx.RemoteAddr())
		}
		return ok
	}, nil
}

func handleSSHSession(s ssh.Session) {
	defer utils.RecoverPanic()
	defer s.Close()
	
	startTime := time.Now()
	username := s.User()
	remoteAddr := s.RemoteAddr().String()
	
	if username == "" {
		username = "guest"
	}
	
	// Validate username
	if err := utils.ValidateUsername(username); err != nil {
		logger.Warn("Invalid username attempt: %s from %s", username, remoteAddr)
		fmt.Fprintf(s, "Error: Invalid username\r\n")
		return
	}
	
	logger.LogConnection(username, remoteAddr)
	defer func() {
		logger.LogDisconnection(username, time.Since(startTime))
	}()

	// Load config to get data directory
	cfg, err := config.LoadConfig(*cfgPath)
	if err != nil {
		cfg = &config.DefaultConfig
	}
	
	userDataDir := filepath.Join(cfg.Server.DataDir, username)

	// Create user directory if it doesn't exist
	if err := os.MkdirAll(userDataDir, 0700); err != nil {
		logger.Error("Failed to create user directory for %s: %v", username, err)
		fmt.Fprintf(s, "Error: Failed to create user directory\r\n")
		return
	}

	// Request PTY for proper terminal handling
	pty, winCh, isPty := s.Pty()
	if !isPty {
		// PTY not allocated - send message and use defaults
		fmt.Fprintf(s, "PTY required. Please connect with: ssh -t -p %s %s@localhost\r\n", *port, username)
		fmt.Fprintf(s, "Using default terminal size...\r\n")
		width, height := 80, 24
		app := NewApp(username, userDataDir)
		if err := app.Run(s, width, height); err != nil {
			fmt.Fprintf(s, "Error: %v\r\n", err)
		}
		return
	}

	// Clear screen and move cursor to top, then hide cursor
	fmt.Fprintf(s, "\x1b[2J\x1b[H\x1b[?25l")

	// Initialize and run TUI
	app := NewApp(username, userDataDir)
	
	// Handle window resize
	go func() {
		for win := range winCh {
			if app.program != nil {
				app.program.Send(tea.WindowSizeMsg{
					Width:  win.Width,
					Height: win.Height,
				})
			}
		}
	}()
	
	// Run the app (it will send initial window size)
	if err := app.Run(s, pty.Window.Width, pty.Window.Height); err != nil {
		logger.Error("App error for user %s: %v", username, err)
		fmt.Fprintf(s, "Error: %v\r\n", err)
	}
}

// Authentication removed - using NoClientAuth for terminal.shop-like experience

