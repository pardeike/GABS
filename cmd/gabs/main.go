// cmd/gabs/main.go
// Go 1.22+
//
// GABS - Game Agent Bridge Server
// Simplified architecture: Configuration-first approach with MCP-native game management

package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/pardeike/gabs/internal/config"
	"github.com/pardeike/gabs/internal/mcp"
	"github.com/pardeike/gabs/internal/process"
	"github.com/pardeike/gabs/internal/steam"
	"github.com/pardeike/gabs/internal/util"
	"github.com/pardeike/gabs/internal/version"
)

const defaultBackoff = "100ms..1s"

type options struct {
	subcmd string

	// Server transport
	transport string // "stdio" or "http"
	httpAddr  string // address for HTTP mode

	// Config + runtime
	configDir  string
	logLevel   string
	backoffMin time.Duration
	backoffMax time.Duration

	// Policy
	graceStop time.Duration
}

func main() {
	if handled, exitCode := steam.RunReadinessProbeChild(os.Args[1:], os.Stdout); handled {
		os.Exit(exitCode)
	}

	runtime.GOMAXPROCS(runtime.NumCPU())

	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}

	subcmd := os.Args[1]
	if subcmd == "-h" || subcmd == "--help" || subcmd == "help" {
		usage()
		return
	}
	if subcmd == "-v" || subcmd == "--version" {
		fmt.Printf("%s %s (%s)\n", "gabs", version.Get(), version.GetCommit())
		return
	}

	var remainingArgs []string
	var transport string
	var httpAddr string

	// Handle server subcommands
	if subcmd == "server" {
		if len(os.Args) >= 3 {
			serverMode := os.Args[2]
			if serverMode == "http" || serverMode == "stdio" {
				transport = serverMode
				remainingArgs = os.Args[3:] // Skip "server" and transport mode
			} else {
				// Treat as flag-based syntax
				transport = ""              // Will be determined by flags
				remainingArgs = os.Args[2:] // Skip only "server"
			}
		} else {
			// Default to stdio when no transport specified
			transport = "stdio"
			remainingArgs = os.Args[2:]
		}
	} else {
		remainingArgs = os.Args[2:]
	}

	fs := flag.NewFlagSet(subcmd, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)

	var (
		httpAddrFlag = fs.String("http", "", "Run MCP as HTTP on addr")
		httpAddrNew  = fs.String("addr", "localhost:8080", "HTTP server address (for 'gabs server http' command)")
		configDir    = fs.String("configDir", "", "Override GABS config directory")
		logLevel     = fs.String("log-level", "info", "Log level: trace|debug|info|warn|error")
		backoff      = fs.String("reconnectBackoff", defaultBackoff, "Reconnect backoff window, e.g. '100ms..1s'")
		grace        = fs.Duration("grace", 3*time.Second, "Graceful stop timeout before kill")
	)

	// Hoist process-wide flags out of the argument vector first: the flag
	// package stops at the first positional, so a flag written after the
	// subcommand (`gabs games list --configDir /path`) would otherwise be
	// silently ignored and run against the default config directory.
	globalArgs, subcmdArgs, hoistErr := hoistGlobalFlags(remainingArgs)
	if hoistErr != nil {
		fmt.Fprintf(os.Stderr, "%v\n", hoistErr)
		os.Exit(2)
	}

	if err := fs.Parse(globalArgs); err != nil {
		os.Exit(2)
	}

	// Determine final transport and httpAddr
	if subcmd == "server" {
		if transport == "" {
			// Use --http flag
			if *httpAddrFlag != "" {
				transport = "http"
				httpAddr = *httpAddrFlag
			} else {
				transport = "stdio"
			}
		} else if transport == "http" {
			httpAddr = *httpAddrNew
		}
	}

	min, max, err := parseBackoff(*backoff)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid --reconnectBackoff: %v\n", err)
		os.Exit(2)
	}

	opts := options{
		subcmd:     subcmd,
		transport:  transport,
		httpAddr:   httpAddr,
		configDir:  *configDir,
		logLevel:   *logLevel,
		backoffMin: min,
		backoffMax: max,
		graceStop:  *grace,
	}

	// Initialize structured logger to stderr only
	log := util.NewLogger(opts.logLevel)

	// Suppress startup log for "games" and "version" commands to keep output clean for terminal usage
	if subcmd != "games" && subcmd != "version" {
		log.Infow("starting gabs", "version", version.Get(), "commit", version.GetCommit(), "built", version.GetBuildDate(), "subcmd", subcmd)
	}

	// Context with OS signals
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	var exitCode int
	switch subcmd {
	case "server":
		exitCode = runServer(ctx, log, opts)
	case "games":
		exitCode = manageGames(ctx, log, opts, subcmdArgs)
	case "version":
		fmt.Printf("%s %s (%s)\n", "gabs", version.Get(), version.GetCommit())
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand: %s\n", subcmd)
		usage()
		os.Exit(2)
	}

	os.Exit(exitCode)
}

func usage() {
	fmt.Fprintf(os.Stderr, `gabs %s

GABS - Game Agent Bridge Server
Configuration-first approach with MCP-native game management

Usage:
  gabs <subcommand> [flags]

Subcommands:
  server stdio     Start the GABS MCP server on stdio (default)
  server http      Start the GABS MCP server on HTTP
  server           Start the GABS MCP server (stdio)
  games            Manage game configurations
  version          Print version information

Server flags:
  --addr <addr>                 HTTP server address (default: localhost:8080)
  --http <addr>                 Run MCP as HTTP on address
  --configDir <dir>             Override GABS config directory  
  --reconnectBackoff <min..max> Reconnect backoff window (default %s)
  --log-level <lvl>             trace|debug|info|warn|error
  --grace <dur>                 Graceful stop timeout (default 3s)

Game management:
  gabs games list               List configured game IDs (simplified output)
  gabs games add <id>           Add a new game configuration (interactive)
  gabs games remove <id>        Remove a game configuration
  gabs games show <id>          Show details for a game
  gabs games doctor <id>        Diagnose one game configuration
  gabs games repair <id>        Apply safe repairs for one game configuration
  gabs games start <id>         Launch a game (attachment deferred to games_connect)
  gabs games status [<id>]      Show runtime status from the persisted claim
  gabs games stop <id>          Stop a running game
  gabs games kill <id>          Force terminate a running game

Examples:
  # Start GABS MCP server (stdio)
  gabs server
  gabs server stdio
  
  # Start GABS MCP server (HTTP)  
  gabs server http
  gabs server http --addr localhost:8080
  
  # Legacy flag syntax
  gabs server --http localhost:8080
  
  # Add a new game configuration
  gabs games add factory
  
  # List configured games (shows only game IDs)
  gabs games list

API Key Configuration:
  Add "apiKey": "your-secret-key" to your GABS config file to enable
  HTTP authentication. Clients must include: Authorization: Bearer your-secret-key

Once the server is running, use MCP tools to manage games:
  games_list        List configured game IDs (simplified for AI)
  games_status      Check status of specific games
  games_start       Start a game
  games_stop        Gracefully stop a game
  games_kill        Force terminate a game
`, version.Get(), defaultBackoff)
}

// === Server Command ===

// configuredMCPServer is the production lifecycle surface runServer owns. The
// narrow interface keeps exit orchestration independently testable: main calls
// os.Exit immediately after runServer, so cleanup must complete here rather
// than relying on deferred work above main.
type configuredMCPServer interface {
	ServeStdio(context.Context) error
	ServeHTTP(context.Context, string) error
	Shutdown()
}

// serveConfiguredMCP runs the selected transport and closes the MCP/GABP
// runtime on every exit path. HTTP observes ctx and performs its own graceful
// net/http shutdown, so cancellation waits for that serving goroutine. Stdio's
// reader can be blocked in an OS stdin read that context cancellation cannot
// interrupt; after Server.Shutdown has joined all owned background work, the
// process may return without waiting for that reader goroutine (main exits next).
func serveConfiguredMCP(ctx context.Context, log util.Logger, opts options, server configuredMCPServer) int {
	errCh := make(chan error, 1)
	go func() {
		if opts.transport == "stdio" || (opts.transport == "" && opts.httpAddr == "") {
			log.Infow("starting MCP server", "transport", "stdio")
			errCh <- server.ServeStdio(ctx)
			return
		}
		log.Infow("starting MCP server", "transport", "http", "addr", opts.httpAddr)
		errCh <- server.ServeHTTP(ctx, opts.httpAddr)
	}()

	select {
	case <-ctx.Done():
		log.Infow("shutdown signal received")
		server.Shutdown()
		if opts.transport == "http" {
			// ServeHTTP owns the listener and request drain. Its context path is
			// bounded by the transport's graceful-shutdown timeout.
			if err := <-errCh; err != nil {
				log.Errorw("server graceful shutdown failed", "error", err)
				return 1
			}
		}
		return 0
	case err := <-errCh:
		server.Shutdown()
		if err != nil {
			log.Errorw("server exited with error", "error", err)
			return 1
		}
		return 0
	}
}

func runServer(ctx context.Context, log util.Logger, opts options) int {
	// One load: the seeded store's initial snapshot IS the validated
	// startup configuration (design/09 — startup with an invalid config
	// fails; no empty-config fallback that would drop an apiKey).
	cp, err := config.NewConfigPaths(opts.configDir)
	if err != nil {
		log.Errorw("failed to resolve config path", "error", err)
		return 1
	}
	store, snap, cfgErr := config.NewSeededStore(cp.GetMainConfigPath())
	if snap == nil {
		log.Errorw("failed to load games config", "error", cfgErr)
		return 1
	}
	if cfgErr != nil {
		log.Errorw("failed to load games config", "error", cfgErr)
		return 1
	}
	gamesConfig := snap.Config

	log.Debugw("starting per-session GABS server", "transport", opts.transport, "configDir", opts.configDir)
	log.Infow("loaded games configuration", "gameCount", len(gamesConfig.Games))

	// Create MCP server with game management tools
	server := mcp.NewServer(log)
	server.SetConfigDir(opts.configDir)

	// Set API key for HTTP authentication if configured
	if gamesConfig.APIKey != "" {
		server.SetAPIKey(gamesConfig.APIKey)
		log.Infow("API key authentication enabled for HTTP server")
	}

	// Register game management tools (startup-only settings come from the
	// initial load; per-call config comes from the hot-reload store below)
	server.RegisterGameManagementTools(gamesConfig, opts.backoffMin, opts.backoffMax)

	// Hot config reload: handlers fetch a fresh snapshot per call; the
	// store already holds the validated startup snapshot as last-known-good.
	server.SetConfigStore(store)

	return serveConfiguredMCP(ctx, log, opts, server)
}

// === Games Configuration Management ===

func manageGames(ctx context.Context, log util.Logger, opts options, args []string) int {
	if len(args) == 0 {
		fmt.Fprintf(os.Stderr, "Please specify what you'd like to do with games.\n\n")
		showGamesUsage()
		return 2
	}

	// A literal "--" ends flag interpretation: every later token is a
	// positional, so a canonical dash-prefixed game ID (e.g. "-dash") stays
	// addressable by every action. The marker is removed before dispatch —
	// actions read fixed argument indexes.
	tokens := args
	var escaped []string
	for i, a := range tokens {
		if a == "--" {
			escaped = append([]string{}, tokens[i+1:]...)
			tokens = tokens[:i]
			break
		}
	}
	if len(tokens) == 0 {
		// The "--" preceded even the action; an action name is an operand,
		// so take it from the escaped tokens (`gabs games -- stop -dash`).
		if len(escaped) == 0 {
			fmt.Fprintf(os.Stderr, "Please specify what you'd like to do with games.\n\n")
			showGamesUsage()
			return 2
		}
		tokens, escaped = escaped[:1], escaped[1:]
	}
	action := tokens[0]
	rest := tokens[1:]

	// Reject positionals beyond the action's arity. Actions read a fixed index
	// and previously ignored the remainder, so a misplaced token disappeared
	// without a word.
	if err := checkNoTrailingArgs(action, rest, escaped, trailingAllowanceFor(action)); err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 2
	}
	if trailingAllowanceFor(action) < 0 && len(escaped) > 1 {
		// Self-parsing actions read exactly one positional (the game ID) and
		// then flags. Every token after "--" is a positional, so surplus
		// escaped tokens must never fall back into the flag parser — a
		// re-interpreted "--forget-runtime" would follow the destructive path.
		fmt.Fprintf(os.Stderr, "games %s takes only the game ID after \"--\"; place flags before it (unexpected: %s)\n",
			action, strings.Join(escaped[1:], " "))
		return 2
	}
	// Escaped tokens are positionals: they fill the positional slots FIRST so
	// an action's own flag parser, which reads everything after the game ID,
	// can never re-interpret them as options.
	args = append(append([]string{action}, escaped...), rest...)

	switch action {
	case "list":
		return listGames(log, opts.configDir)
	case "add":
		if len(args) < 2 {
			fmt.Fprintf(os.Stderr, "games add requires a game ID\n")
			return 2
		}
		return addGame(log, args[1], opts.configDir)
	case "remove":
		if len(args) < 2 {
			fmt.Fprintf(os.Stderr, "games remove requires a game ID\n")
			return 2
		}
		return removeGame(log, args[1], opts.configDir)
	case "show":
		if len(args) < 2 {
			fmt.Fprintf(os.Stderr, "games show requires a game ID\n")
			return 2
		}
		return showGame(log, args[1], opts.configDir)
	case "doctor":
		if len(args) < 2 {
			fmt.Fprintf(os.Stderr, "games doctor requires a game ID\n")
			return 2
		}
		showLastGood := false
		for _, a := range args[2:] {
			switch a {
			case "--show-last-good":
				showLastGood = true
			default:
				fmt.Fprintf(os.Stderr, "unknown doctor flag: %s\n", a)
				return 2
			}
		}
		return runDoctor(log, args[1], opts.configDir, showLastGood)
	case "repair":
		if len(args) < 2 {
			fmt.Fprintf(os.Stderr, "games repair requires a game ID\n")
			return 2
		}
		forgetRuntime, assumeYes := false, false
		for _, a := range args[2:] {
			switch a {
			case "--forget-runtime":
				forgetRuntime = true
			case "--yes", "-y":
				assumeYes = true
			default:
				fmt.Fprintf(os.Stderr, "unknown repair flag: %s\n", a)
				return 2
			}
		}
		if forgetRuntime {
			return forgetRuntimeClaim(args[1], opts.configDir, assumeYes, os.Stdin, os.Stdout)
		}
		return repairGame(log, args[1], opts.configDir)
	case "start":
		if len(args) < 2 {
			fmt.Fprintf(os.Stderr, "games start requires a game ID\n")
			return 2
		}
		profile, rawInputs, perr := parseStartFlags(args[2:])
		if perr != nil {
			fmt.Fprintf(os.Stderr, "%v\n", perr)
			return 2
		}
		return startGameCLI(log, args[1], opts.configDir, profile, rawInputs)
	case "status":
		id := ""
		if len(args) >= 2 {
			id = args[1]
		}
		return statusGameCLI(log, id, opts.configDir)
	case "stop":
		if len(args) < 2 {
			fmt.Fprintf(os.Stderr, "games stop requires a game ID\n")
			return 2
		}
		return stopGameCLI(log, args[1], opts.configDir, process.OperationActionStop)
	case "kill":
		if len(args) < 2 {
			fmt.Fprintf(os.Stderr, "games kill requires a game ID\n")
			return 2
		}
		return stopGameCLI(log, args[1], opts.configDir, process.OperationActionKill)
	default:
		fmt.Fprintf(os.Stderr, "unknown games action: %s\n", action)
		return 2
	}
}

func listGames(log util.Logger, configDir string) int {
	gamesConfig, err := config.LoadGamesConfigFromDir(configDir)
	if err != nil {
		log.Errorw("failed to load games config", "error", err)
		return 1
	}

	games := gamesConfig.ListGames()
	if len(games) == 0 {
		fmt.Println("No games configured. Use 'gabs games add <id>' to add games.")
		return 0
	}

	for _, game := range games {
		fmt.Println(game.ID)
	}
	return 0
}

func addGame(log util.Logger, gameID string, configDir string) int {
	gamesConfig, err := config.LoadGamesConfigFromDir(configDir)
	if err != nil {
		log.Errorw("failed to load games config", "error", err)
		return 1
	}

	// Check if game already exists
	if _, exists := gamesConfig.GetGame(gameID); exists {
		fmt.Printf("Game '%s' already exists. Use 'gabs games show %s' to view it.\n", gameID, gameID)
		return 1
	}

	// For automated environments, provide a minimal config
	if !isInteractive() {
		game := config.GameConfig{
			ID:         gameID,
			Name:       gameID,
			LaunchMode: "DirectPath",
			Target:     "",
		}
		if err := gamesConfig.AddGame(game); err != nil {
			log.Errorw("invalid game configuration", "error", err)
			return 1
		}

		if err := config.SaveGamesConfigToDir(gamesConfig, configDir); err != nil {
			log.Errorw("failed to save games config", "error", err)
			return 1
		}

		fmt.Printf("Game '%s' added with minimal configuration. Configure it manually or edit the config file.\n", gameID)
		return 0
	}

	// Interactive game configuration
	fmt.Printf("Adding game configuration for '%s':\n", gameID)
	game := config.GameConfig{
		ID:         gameID,
		Name:       promptString("Game Name", gameID),
		LaunchMode: promptChoice("Launch Mode", "DirectPath", []string{"DirectPath", "SteamManaged", "SteamAppId", "EpicAppId", "CustomCommand"}),
	}

	// Enhance target prompt for DirectPath mode with platform-specific help
	var targetPrompt string
	switch game.LaunchMode {
	case "DirectPath":
		if runtime.GOOS == "darwin" {
			targetPrompt = "Target (executable path or .app bundle)"
		} else {
			targetPrompt = "Target (executable path)"
		}
	case "SteamManaged", "SteamAppId":
		targetPrompt = "Target (Steam App ID)"
	default:
		targetPrompt = "Target (path/id)"
	}

	game.Target = promptString(targetPrompt, "")

	// For DirectPath on macOS, resolve .app bundles to actual executables
	if game.LaunchMode == "DirectPath" && game.Target != "" {
		if resolvedTarget, err := resolveMacOSAppBundle(game.Target); err == nil && resolvedTarget != game.Target {
			fmt.Printf("✓ Resolved app bundle to executable: %s\n", resolvedTarget)
			game.Target = resolvedTarget
		}
	}

	if game.LaunchMode == "DirectPath" || game.LaunchMode == "SteamManaged" || game.LaunchMode == "CustomCommand" {
		workingDir := promptString("Working Directory (optional)", "")
		if workingDir != "" {
			game.WorkingDir = workingDir
		}
	}

	// Ask for optional stop process name for better game termination control
	// For launcher-based games (Steam/Epic), this is required
	var stopProcessName string
	if game.LaunchMode == "SteamAppId" || game.LaunchMode == "EpicAppId" {
		stopProcessName = promptString(fmt.Sprintf("Stop Process Name (REQUIRED for %s games)", game.LaunchMode), "")
		for stopProcessName == "" {
			fmt.Printf("⚠️  Stop Process Name is required for %s games to enable proper game termination.\n", game.LaunchMode)
			fmt.Printf("   Without it, GABS can only stop the launcher process, not the actual game.\n")
			fmt.Printf("   Examples: 'GameName.exe' for AdventureGame, 'java' for FactorySim\n")
			stopProcessName = promptString(fmt.Sprintf("Stop Process Name (REQUIRED for %s games)", game.LaunchMode), "")
		}
	} else {
		stopProcessName = promptString("Stop Process Name (optional - for better game stopping)", "")
	}
	if stopProcessName != "" {
		game.StopProcessName = stopProcessName
	}

	description := promptString("Description (optional)", "")
	if description != "" {
		game.Description = description
	}

	if err := gamesConfig.AddGame(game); err != nil {
		log.Errorw("invalid game configuration", "error", err)
		return 1
	}

	if err := config.SaveGamesConfigToDir(gamesConfig, configDir); err != nil {
		log.Errorw("failed to save games config", "error", err)
		return 1
	}

	fmt.Printf("Game '%s' added successfully.\n", gameID)
	return 0
}

func removeGame(log util.Logger, gameID string, configDir string) int {
	gamesConfig, err := config.LoadGamesConfigFromDir(configDir)
	if err != nil {
		log.Errorw("failed to load games config", "error", err)
		return 1
	}

	if !gamesConfig.RemoveGame(gameID) {
		fmt.Printf("Game '%s' not found.\n", gameID)
		return 1
	}

	if err := config.SaveGamesConfigToDir(gamesConfig, configDir); err != nil {
		log.Errorw("failed to save games config", "error", err)
		return 1
	}

	fmt.Printf("Game '%s' removed successfully.\n", gameID)
	return 0
}

func showGame(log util.Logger, gameID string, configDir string) int {
	gamesConfig, err := config.LoadGamesConfigFromDir(configDir)
	if err != nil {
		log.Errorw("failed to load games config", "error", err)
		return 1
	}

	game, exists := gamesConfig.GetGame(gameID)
	if !exists {
		fmt.Printf("Game '%s' not found.\n", gameID)
		return 1
	}

	fmt.Printf("Game Configuration: %s\n", game.ID)
	fmt.Printf("  Name: %s\n", game.Name)
	fmt.Printf("  Launch Mode: %s\n", game.LaunchMode)
	fmt.Printf("  Target: %s\n", game.Target)
	if game.WorkingDir != "" {
		fmt.Printf("  Working Directory: %s\n", game.WorkingDir)
	}
	if len(game.Args) > 0 {
		fmt.Printf("  %s: %s\n", config.ArgumentsLabel(*game), strings.Join(game.Args, " "))
	}
	if game.StopProcessName != "" {
		fmt.Printf("  Stop Process Name: %s\n", game.StopProcessName)
	}
	if game.GABPMode != "" {
		fmt.Printf("  GABP Mode: %s\n", game.GABPMode)
	}
	if game.Description != "" {
		fmt.Printf("  Description: %s\n", game.Description)
	}
	// The CLI renders the same launch-context text as games_show so the two
	// frontends agree on what is discoverable.
	fmt.Print(config.DescribeLaunchContexts(*game))

	return 0
}

// forgetRuntimeClaim is the `repair <id> --forget-runtime` escape hatch
// (design/07:99): it prints the claim's evidence and removes it after
// confirmation, WITHOUT verifying the process is gone — the human is the gate.
// It operates on the claim, not config, so a game already edited out of config
// (and a corrupt/unreadable claim) is still forgettable. It is CLI-only (no MCP
// tool can forget state, design/07:100). Removal takes the cross-process
// transition lock but deliberately bypasses liveness/fencing and does NOT
// reconcile pending history credits — forget exists precisely to clear a claim
// that fenced removal will not, and a corrupt claim cannot be reconciled.
func forgetRuntimeClaim(gameID, configDir string, assumeYes bool, in io.Reader, out io.Writer) int {
	// Read the exact bytes ONCE: the evidence shown and the identity confirmed
	// are the same bytes, so a successor published mid-prompt cannot be deleted
	// unseen.
	data, digest, found, err := process.ReadRuntimeClaim(gameID, configDir)
	if err != nil {
		fmt.Fprintf(out, "Cannot access a runtime claim for '%s': %v\n", gameID, err)
		return 1
	}
	if !found {
		fmt.Fprintf(out, "No runtime claim for '%s'; nothing to forget.\n", gameID)
		return 0
	}

	claim, parseErr := process.ParseRuntimeClaim(data)
	fmt.Fprintf(out, "Runtime claim for '%s':\n", gameID)
	if parseErr != nil || claim == nil {
		fmt.Fprintf(out, "  (unreadable/corrupt claim: %v)\n", parseErr)
	} else {
		fmt.Fprintf(out, "  phase:       %s\n", claim.Phase)
		fmt.Fprintf(out, "  status:      %s\n", claim.Status)
		fmt.Fprintf(out, "  launchID:    %s\n", claim.LaunchID)
		if claim.GamePID > 0 {
			fmt.Fprintf(out, "  workloadPID: %d\n", claim.GamePID)
		}
		if claim.Attachment != nil && claim.Attachment.OwnerPID > 0 {
			fmt.Fprintf(out, "  ownerPID:    %d\n", claim.Attachment.OwnerPID)
		}
		if op := claim.Operation; op != nil {
			fmt.Fprintf(out, "  operation:   %s (in progress)\n", op.Action)
		}
	}
	fmt.Fprintf(out, "\nForgetting removes the claim WITHOUT verifying the process is gone.\n")
	fmt.Fprintf(out, "Only do this if the launch is provably gone.\n")

	reader := bufio.NewReader(in)
	if !assumeYes {
		fmt.Fprintf(out, "Forget this runtime claim? [y/N] ")
		if !readYes(reader) {
			fmt.Fprintf(out, "Aborted; the runtime claim was not removed.\n")
			return 1
		}
	}

	// The primitive takes the transition lock, verifies the digest still matches,
	// and reconciles pending credits before removal.
	err = process.ForceForgetRuntimeClaim(gameID, configDir, digest, false)
	switch {
	case err == nil:
		fmt.Fprintf(out, "Removed the runtime claim for '%s'.\n", gameID)
		return 0
	case errors.Is(err, process.ErrForgetClaimChanged):
		fmt.Fprintf(out, "The runtime claim changed since its evidence was shown (a new launch was published). Re-run to review the current claim.\n")
		return 1
	case errors.Is(err, process.ErrForgetPendingUnreconciled), errors.Is(err, process.ErrForgetCorruptClaim):
		fmt.Fprintf(out, "\nWARNING: %v.\n", err)
		fmt.Fprintf(out, "Removing now DISCARDS any pending history credits (clean stops / verified deliveries) for this claim.\n")
		if !assumeYes {
			fmt.Fprintf(out, "Discard pending credits and remove anyway? [y/N] ")
			if !readYes(reader) {
				fmt.Fprintf(out, "Aborted; the runtime claim was not removed.\n")
				return 1
			}
		}
		if derr := process.ForceForgetRuntimeClaim(gameID, configDir, digest, true); derr != nil {
			if errors.Is(derr, process.ErrForgetClaimChanged) {
				fmt.Fprintf(out, "The runtime claim changed again; re-run to review it.\n")
				return 1
			}
			fmt.Fprintf(out, "Failed to remove the runtime claim for '%s': %v\n", gameID, derr)
			return 1
		}
		fmt.Fprintf(out, "Removed the runtime claim for '%s' (pending credits discarded).\n", gameID)
		return 0
	default:
		fmt.Fprintf(out, "Failed to remove the runtime claim for '%s': %v\n", gameID, err)
		return 1
	}
}

func readYes(r *bufio.Reader) bool {
	line, _ := r.ReadString('\n')
	resp := strings.ToLower(strings.TrimSpace(line))
	return resp == "y" || resp == "yes"
}

func repairGame(log util.Logger, gameID string, configDir string) int {
	gamesConfig, err := config.LoadGamesConfigFromDir(configDir)
	if err != nil {
		log.Errorw("failed to load games config", "error", err)
		return 1
	}

	game, exists := gamesConfig.GetGame(gameID)
	if !exists {
		fmt.Printf("Game '%s' not found.\n", gameID)
		return 1
	}

	switch game.LaunchMode {
	case "SteamAppId", "SteamManaged":
		app, err := steam.ResolveApp(game.Target)
		if err != nil {
			fmt.Printf("Steam repair failed: %v\n", err)
			return 1
		}
		if err := steam.EnsureAppIDFile(app); err != nil {
			fmt.Printf("Steam app id repair failed: %v\n", err)
			return 1
		}
		if game.LaunchMode == "SteamAppId" {
			game.LaunchMode = "SteamManaged"
			gamesConfig.Games[game.ID] = *game
			if err := backupGamesConfig(configDir); err != nil {
				fmt.Printf("Failed to back up config: %v\n", err)
				return 1
			}
			if err := config.SaveGamesConfigToDir(gamesConfig, configDir); err != nil {
				log.Errorw("failed to save games config", "error", err)
				return 1
			}
			fmt.Printf("Updated '%s' from SteamAppId to SteamManaged.\n", game.ID)
		}
		fmt.Printf("Steam app id file ready: %s\n", app.AppIDFilePath)
		printSteamAppResolution(app)
		return 0
	default:
		fmt.Printf("No automatic repair available for launch mode %s.\n", game.LaunchMode)
		return 0
	}
}

// === Helper Functions ===

func showGamesUsage() {
	fmt.Fprintf(os.Stderr, `Game Management Commands:
  gabs games list               List configured game IDs (simplified output)
  gabs games add <id>           Add a new game configuration (interactive)
  gabs games remove <id>        Remove a game configuration
  gabs games show <id>          Show details for a game
  gabs games doctor <id> [--show-last-good]
                                Diagnose one game (profile-aware): config +
                                launch target, resolved hooks + conflation
                                lint, broadly-readable-file warnings, and the
                                full track record; --show-last-good prints the
                                last-known-good context for an edited game
  gabs games repair <id>        Apply safe repairs for one game configuration
  gabs games start <id> [--profile NAME] [--input NAME=VALUE]...
                                Launch a game and verify it started; attachment
                                is deferred to a later server games_connect
  gabs games status [<id>]      Show runtime status from the persisted claim
  gabs games stop <id>          Stop a running game via its stop mechanism
  gabs games kill <id>          Force terminate a running game

Examples:
  gabs games list               # See game IDs only (AI-friendly)
  gabs games add factory      # Add a new game called 'factory'
  gabs games show factory     # View configuration for 'factory'
  gabs games doctor factory   # Diagnose launch configuration
  gabs games repair factory   # Apply safe launch repairs
  gabs games remove factory   # Remove the 'factory' configuration
  gabs games start factory --profile fast --input seed=42
  gabs games status factory   # Is it running?
  gabs games stop factory     # Stop it
`)
}

func printSteamAppResolution(app steam.App) {
	fmt.Printf("Steam app: %s", app.AppID)
	if app.Name != "" {
		fmt.Printf(" (%s)", app.Name)
	}
	fmt.Println()
	fmt.Printf("Install path: %s\n", app.InstallPath)
	fmt.Printf("Executable: %s\n", app.Executable)
	fmt.Printf("Working directory: %s\n", app.WorkingDir)
}

func backupGamesConfig(configDir string) error {
	cp, err := config.NewConfigPaths(configDir)
	if err != nil {
		return err
	}
	configPath := cp.GetMainConfigPath()
	data, err := os.ReadFile(configPath)
	if err != nil {
		return err
	}
	backupPath := fmt.Sprintf("%s.bak.%s", configPath, time.Now().Format("20060102-150405"))
	return os.WriteFile(backupPath, data, 0644)
}

// isInteractive checks if the program is running in an interactive terminal
func isInteractive() bool {
	// Check if stdin is a terminal
	fileInfo, _ := os.Stdin.Stat()
	return (fileInfo.Mode() & os.ModeCharDevice) != 0
}

func promptString(prompt, defaultValue string) string {
	if defaultValue != "" {
		fmt.Printf("%s [%s]: ", prompt, defaultValue)
	} else {
		fmt.Printf("%s: ", prompt)
	}

	// Use bufio.Scanner to read the entire line, including spaces
	scanner := bufio.NewScanner(os.Stdin)
	if scanner.Scan() {
		input := strings.TrimSpace(scanner.Text())
		if input == "" {
			return defaultValue
		}
		return input
	}

	// If scan failed or reached EOF, return default value
	return defaultValue
}

func promptChoice(prompt, defaultValue string, choices []string) string {
	fmt.Printf("%s ", prompt)
	if len(choices) > 0 {
		fmt.Printf("(%s)", strings.Join(choices, "|"))
	}
	if defaultValue != "" {
		fmt.Printf(" [%s]", defaultValue)
	}
	fmt.Print(": ")

	// Use bufio.Scanner to read the entire line, including spaces
	scanner := bufio.NewScanner(os.Stdin)
	var input string
	if scanner.Scan() {
		input = strings.TrimSpace(scanner.Text())
	}

	if input == "" {
		return defaultValue
	}

	// Validate choice
	for _, choice := range choices {
		if input == choice {
			return input
		}
	}

	fmt.Printf("Invalid choice. Please select one of: %s\n", strings.Join(choices, ", "))
	return promptChoice(prompt, defaultValue, choices)
}

// resolveMacOSAppBundle resolves a macOS .app bundle path to the actual executable inside it
func resolveMacOSAppBundle(appPath string) (string, error) {
	// Only process on macOS and only for .app bundles
	if runtime.GOOS != "darwin" || !strings.HasSuffix(appPath, ".app") {
		return appPath, nil
	}

	// Check if the app bundle exists
	if _, err := os.Stat(appPath); os.IsNotExist(err) {
		return appPath, nil // Return original path if it doesn't exist (user might be entering a path that doesn't exist yet)
	}

	// Look for executables in Contents/MacOS/
	macOSDir := filepath.Join(appPath, "Contents", "MacOS")
	if _, err := os.Stat(macOSDir); os.IsNotExist(err) {
		// Not a standard app bundle structure, but might be valid - warn user
		fmt.Printf("⚠️  Warning: %s doesn't appear to be a standard app bundle (missing Contents/MacOS)\n", filepath.Base(appPath))
		return appPath, nil
	}

	entries, err := os.ReadDir(macOSDir)
	if err != nil {
		fmt.Printf("⚠️  Warning: Cannot read Contents/MacOS directory in %s\n", filepath.Base(appPath))
		return appPath, nil
	}

	var executables []string
	appName := strings.TrimSuffix(filepath.Base(appPath), ".app")

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}

		// Check if file is executable
		fullPath := filepath.Join(macOSDir, entry.Name())
		if info, err := os.Stat(fullPath); err == nil {
			if info.Mode()&0111 != 0 { // Has execute permission
				executables = append(executables, entry.Name())
			}
		}
	}

	if len(executables) == 0 {
		fmt.Printf("⚠️  Warning: No executable files found in %s/Contents/MacOS\n", filepath.Base(appPath))
		return appPath, nil
	}

	// If there's only one executable, use it
	if len(executables) == 1 {
		fmt.Printf("🔍 Found executable: %s\n", executables[0])
		return filepath.Join(macOSDir, executables[0]), nil
	}

	// Multiple executables - try to find one that matches the app name
	for _, executable := range executables {
		if strings.Contains(strings.ToLower(executable), strings.ToLower(appName)) {
			fmt.Printf("🔍 Found matching executable: %s\n", executable)
			return filepath.Join(macOSDir, executable), nil
		}
	}

	// Multiple executables, none match app name - let user choose
	fmt.Printf("\n🔍 Found multiple executables in %s:\n", filepath.Base(appPath))
	for i, executable := range executables {
		fmt.Printf("  %d. %s\n", i+1, executable)
	}

	for {
		choice := promptString("Select executable (1-"+fmt.Sprintf("%d", len(executables))+")", "1")
		if choice == "" {
			choice = "1"
		}

		// Parse choice
		var index int
		if _, err := fmt.Sscanf(choice, "%d", &index); err == nil && index >= 1 && index <= len(executables) {
			selectedExecutable := executables[index-1]
			fmt.Printf("✓ Selected: %s\n", selectedExecutable)
			return filepath.Join(macOSDir, selectedExecutable), nil
		}

		fmt.Printf("Please enter a number between 1 and %d\n", len(executables))
	}
}

func parseBackoff(s string) (time.Duration, time.Duration, error) {
	// Parse "<min>..<max>" format
	// Examples: "100ms..1s", "1s..30s", "250ms..inf"
	switch {
	case s == "", s == defaultBackoff:
		return 100 * time.Millisecond, 1 * time.Second, nil
	default:
		// Split on ".."
		parts := strings.Split(s, "..")
		if len(parts) != 2 {
			return 100 * time.Millisecond, 1 * time.Second, fmt.Errorf("invalid format, expected 'min..max'")
		}

		min, err := time.ParseDuration(parts[0])
		if err != nil {
			return 100 * time.Millisecond, 1 * time.Second, fmt.Errorf("invalid min duration: %w", err)
		}
		if min < 0 {
			return 100 * time.Millisecond, 1 * time.Second, fmt.Errorf("min duration cannot be negative")
		}

		var max time.Duration
		if parts[1] == "inf" {
			max = time.Hour * 24 // Large duration for "infinite"
		} else {
			max, err = time.ParseDuration(parts[1])
			if err != nil {
				return 100 * time.Millisecond, 1 * time.Second, fmt.Errorf("invalid max duration: %w", err)
			}
			if max < 0 {
				return 100 * time.Millisecond, 1 * time.Second, fmt.Errorf("max duration cannot be negative")
			}
		}

		if min > max {
			return 100 * time.Millisecond, 1 * time.Second, fmt.Errorf("min duration (%v) cannot be greater than max duration (%v)", min, max)
		}

		return min, max, nil
	}
}
