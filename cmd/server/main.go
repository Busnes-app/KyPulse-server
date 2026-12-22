package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Busnes-app/ky-primitives/applysetup"
	"github.com/Busnes-app/ky-primitives/keyfile"
	"github.com/Busnes-app/ky-primitives/logging"
	"github.com/Busnes-app/ky-primitives/password"
	"github.com/Busnes-app/ky-primitives/recoveryclient"
	"github.com/Busnes-app/kypulse-server/internal/api"
	"github.com/Busnes-app/kypulse-server/internal/appversion"
	"github.com/Busnes-app/kypulse-server/internal/backup"
	"github.com/Busnes-app/kypulse-server/internal/config"
	"github.com/Busnes-app/kypulse-server/internal/crypto"
	"github.com/Busnes-app/kypulse-server/internal/kyyard"
	"github.com/Busnes-app/kypulse-server/internal/store"
)

func main() {
	lg, err := newLogger(os.Stderr)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "apply-setup":
			if err := runInstaller(os.Args[2:]); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			return
		case "init-admin":
			runInitAdmin(os.Args[2:])
			return
		case "backup-drill":
			runBackupDrill(os.Args[2:])
			return
		case "export-capsule":
			runExportCapsule(os.Args[2:])
			return
		case "deposit":
			runDeposit()
			return
		case "restore":
			runRestore(os.Args[2:])
			return
		case "audit-verify":
			runAuditVerify()
			return
		case "healthcheck":
			if err := healthcheck(); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			return
		case "version":
			fmt.Println("kypulse v" + appversion.String() + " (Busnes.app KyPulse)")
			return
		}
	}

	runServer(lg)
}

// shutdownTimeout drains in-flight HTTP requests. Backup work is cancelled before the drain
// starts, so an interrupted deposit request can still answer inside it.
const shutdownTimeout = 5 * time.Second

// backupWaitTimeout bounds the wait for cancelled backup work to unwind. The snapshot and the
// upload stop at once; what may still be running is the sealing and local copy of one capsule
// already collected, and the database writes that record the outcome. The two timeouts
// together must stay inside Kubernetes' default 30s termination grace and docker-compose.yml's
// stop_grace_period; TestShutdownBudgetFitsTheGracePeriods holds them in step.
const backupWaitTimeout = 10 * time.Second

func runServer(lg *logging.Logger) {
	cfg, err := config.LoadFromEnv()
	if err != nil {
		fatal("Failed to load configuration: %v", err)
	}
	if err := backup.SweepSnapshots(cfg.Database.DataDir); err != nil {
		fatal("Failed to remove leftover backup snapshots: %v", err)
	}
	if cfg.Backup.AllowPrivateRecovery {
		log.Printf("[BACKUP] KYPULSE_BACKUP_ALLOW_PRIVATE_RECOVERY is on: RFC1918 and CGNAT destinations admitted; loopback, link-local and other reserved addresses remain refused (HTTPS still required)")
	}
	if cfg.Alerts.AllowHTTP {
		log.Printf("[ALERTS] KYPULSE_ALERT_ALLOW_HTTP is on: a plain-http webhook receiver is admitted (loopback and link-local remain refused)")
	}
	if cfg.KyYard.AllowHTTP {
		log.Printf("[KYYARD] KYPULSE_KYYARD_ALLOW_HTTP is on: a plain-http KyYard URL is admitted (loopback and link-local remain refused)")
	}
	if cfg.Database.AuditKeyBesideDB() {
		lg.Log(context.Background(), auditKeyBesideDB, fKeyPath(cfg.Database.AuditKeyPath))
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := store.Open(ctx, cfg.Database)
	if err != nil {
		fatal("Failed to initialize database (%s): %v", cfg.Database.Driver, err)
	}
	defer st.Close()
	if err := loadInstallerConfiguration(ctx, cfg, st); err != nil {
		fatal("Installer configuration invalid: %v", err)
	}
	if pairing := api.DirectoryPairing(cfg.SSO.KySignOnHMACSecret); pairing != "" {
		if err := st.AdoptDirectoryFences(ctx, pairing); err != nil {
			fatal("Failed to take over the directory state of an earlier version: %v", err)
		}
	}
	placed := st.Audit().Placement()
	lg.Log(ctx, auditChainPlaced, fChainMode(placed.Mode), logging.Count(int64(placed.Count)), fChainHead(placed.Head))
	clashes, err := st.Users().UsernameClashes(ctx)
	if err != nil {
		fatal("Failed to check usernames: %v", err)
	}
	for _, c := range clashes {
		lg.Log(ctx, usernameCaseClash, fUsername(c[0]), fOtherUsername(c[1]))
	}

	if err := ensureBootstrapAdmin(ctx, st, cfg.Database.DataDir, lg); err != nil {
		fatal("%v", err)
	}

	mon, pl, err := newMonitor(cfg, st, lg)
	if err != nil {
		fatal("Failed to build the monitor: %v", err)
	}
	yard, err := newKyYard(cfg, st, lg)
	if err != nil {
		fatal("Failed to build the KyYard reader: %v", err)
	}
	if err := yard.Open(ctx); err != nil {
		log.Printf("[KYYARD] the stored pairing cannot be read; pair again in Settings")
	}
	srv := api.NewServer(cfg, st, lg, mon, yard)
	backupCtx, stopBackups := context.WithCancel(ctx)
	defer stopBackups()
	backupDone := make(chan struct{})
	go backupLoop(backupCtx, cfg, st, recoveryclient.NewClient(recoveryclient.Options{AllowPrivate: cfg.Backup.AllowPrivateRecovery}), time.Minute, backupDone)
	monitorDone := make(chan struct{})
	go monitorLoop(ctx, mon, pl, monitorDone)
	kyyardDone := make(chan struct{})
	go kyyardLoop(ctx, yard, kyyardDone)
	collectionDone := make(chan struct{})
	go yard.RunCollection(ctx, kyyard.PullEvery, collectionDone)
	retentionDone := make(chan struct{})
	go logRetentionLoop(ctx, st, cfg.Logs.MaxBytes, lg, retentionDone)

	// JoinHostPort brackets an IPv6 host; one already bracketed ([::]) worked before too.
	addr := net.JoinHostPort(strings.Trim(cfg.Server.Host, "[]"), strconv.Itoa(cfg.Server.Port))
	httpServer := &http.Server{
		Addr:         addr,
		Handler:      srv,
		ReadTimeout:  cfg.Server.ReadTimeout,
		WriteTimeout: cfg.Server.WriteTimeout,
	}

	// Graceful shutdown channel
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)

	closeSetup := startSetupSocket(ctx, lg, cfg.Database.DataDir, srv.ApplyInstaller, func() {
		select {
		case stop <- syscall.SIGTERM:
		default:
		}
	})
	defer closeSetup()

	go func() {
		log.Printf("[KYPULSE] %s listening on http://%s (DB: %s)", cfg.Server.AppName, addr, cfg.Database.Driver)
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			fatal("HTTP server error: %v", err)
		}
	}()

	<-stop
	closeSetup()
	log.Println("[KYPULSE] Shutting down gracefully...")

	// Backups first: a snapshot or upload in flight is aborted now and runs again after the
	// restart, so the waits below take seconds whatever the backup was doing.
	stopBackups()
	srv.StopDetached()

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer shutdownCancel()

	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		log.Printf("Shutdown error: %v", err)
	}
	cancel()
	waitCtx, waitCancel := context.WithTimeout(context.Background(), backupWaitTimeout)
	defer waitCancel()
	waitForBackupWork(waitCtx, backupDone, monitorDone, kyyardDone, srv.WaitDetached)
	<-collectionDone // join cancellation before closing the store
	select {
	case <-retentionDone:
	case <-waitCtx.Done():
		lg.Log(context.Background(), logRetentionAbandoned, logRetentionReason("shutdown_timeout"))
	}
	log.Println("[KYPULSE] Server stopped")
}

// waitForBackupWork blocks until the scheduler loop, every detached handler, the poller and
// the KyYard puller have finished, or until ctx expires. Their slow steps are already
// cancelled: a backup's snapshot and upload stop at once, a delivery in flight gets the alert
// sender's ShutdownGrace (5s), polls and pulls end with their context. What is waited out here
// is the unwinding, so the receipt, key pin, poll results and audit rows are written before
// the store closes.
//
// All waits start before any blocks, and all are bounded by the one context rather than a
// timer channel: a timer channel delivers its value once, so whichever wait consumed it would
// leave the others unbounded. Starting them together matters as much: waited one after the
// other, a stuck scheduled run spends the whole budget and a later wait gets no time at all.
// Past the deadline the work is abandoned and said so; a SIGKILL would have been silent.
func waitForBackupWork(ctx context.Context, backupDone, monitorDone, kyyardDone <-chan struct{}, waitDetached func()) {
	handlersDone := make(chan struct{})
	go func() { defer close(handlersDone); waitDetached() }()

	select {
	case <-backupDone:
	default:
		log.Println("[KYPULSE] waiting for the interrupted scheduled backup to unwind...")
		select {
		case <-backupDone:
		case <-ctx.Done():
			log.Printf("[KYPULSE] abandoning a scheduled backup still unwinding after %s; its outcome may be unrecorded", backupWaitTimeout)
		}
	}
	select {
	case <-handlersDone:
	case <-ctx.Done():
		log.Printf("[KYPULSE] abandoning a detached backup handler still unwinding after %s; its writes may be unrecorded", backupWaitTimeout)
	}
	select {
	case <-monitorDone:
	case <-ctx.Done():
		log.Printf("[KYPULSE] abandoning polls and queued alerts still running after %s", backupWaitTimeout)
	}
	select {
	case <-kyyardDone:
	case <-ctx.Done():
		log.Printf("[KYPULSE] abandoning the KyYard pull still running after %s", backupWaitTimeout)
	}
}

// runBackup seals one capsule and delivers it to every configured destination, for the CLI:
// it builds its own RunConfig because a one-shot failure is reported to the operator and ends.
func runBackup(ctx context.Context, cfg *config.Config, st store.Store) (recoveryclient.Result, error) {
	rc, err := backup.RunConfig(cfg, appversion.String())
	if err != nil {
		return recoveryclient.Result{}, err
	}
	client := recoveryclient.NewClient(recoveryclient.Options{AllowPrivate: cfg.Backup.AllowPrivateRecovery})
	return backup.Run(ctx, cfg, rc, st.Settings(), client)
}

// backupLoop polls the admin's schedule every tick; a change in the UI needs no restart and a
// restart never loses its place, the last attempt is in the database. Cancelling ctx stops the
// wait and interrupts a run in flight (backup.Run); done is closed once the loop has returned,
// after the interrupted run's outcome is recorded.
func backupLoop(ctx context.Context, cfg *config.Config, st store.Store, client recoveryclient.Depositor, tick time.Duration, done chan<- struct{}) {
	defer close(done)
	// Built once: a deployment key that cannot seal is a configuration fault, not a run that
	// might succeed next minute. Run never gets far enough to stamp the attempt, so retrying
	// would log and audit a failure every tick forever.
	rc, err := backup.RunConfig(cfg, appversion.String())
	if err != nil {
		log.Printf("[BACKUP] scheduler disabled: %v", err)
		return
	}
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		next, on, err := recoveryclient.NextRun(cfg.Backup.DepositInterval, backup.Settings(ctx, st.Settings()))
		if err != nil {
			log.Printf("[BACKUP] schedule unreadable: %s", recoveryclient.AuditSafe(err.Error()))
			continue
		}
		if !on || time.Now().Before(next) {
			continue
		}
		res, err := backup.Run(ctx, cfg, rc, st.Settings(), client)
		if errors.Is(err, recoveryclient.ErrNotPaired) || errors.Is(err, recoveryclient.ErrNoDestination) {
			continue // never configured; nothing to report
		}
		recordRun(context.WithoutCancel(ctx), st, "system", res, err)
	}
}

// recordRun audits one run the same way the admin route does, under the actor that started it.
func recordRun(ctx context.Context, st store.Store, actor string, res recoveryclient.Result, err error) {
	action, outcome, details := recoveryclient.Outcome(res, err)
	details["outcome"] = outcome
	_ = st.Audit().LogAudit(ctx, &store.AuditRecord{UserID: actor, Action: action,
		Resource: res.Manifest.CapsuleID, Details: api.AuditDetails(details)})
	message := ""
	if err != nil {
		message = recoveryclient.AuditSafe(err.Error())
	}
	if rerr := backup.RecordRunResult(ctx, st.Settings(), actor == "system", outcome, message); rerr != nil {
		log.Printf("[BACKUP] could not record the run for the Backup page: %v", rerr)
	}
	if err != nil {
		log.Printf("[BACKUP] %s: %s", actor, recoveryclient.AuditSafe(err.Error()))
		return
	}
	log.Printf("[BACKUP] %s: capsule %s (%d bytes) local=%q deposited=%t", actor, res.Manifest.CapsuleID, res.SizeBytes, res.LocalPath, res.Receipt != nil)
}

// startSetupSocket opens the installer setup socket. A data directory whose ancestry the
// socket refuses (typically group-writable, as `mkdir` leaves it under umask 002) turns
// installer setup off and is logged instead of stopping the server; any other failure,
// such as another process owning the socket, still stops it.
func startSetupSocket(ctx context.Context, lg *logging.Logger, dataDir string, apply func(context.Context, []byte, bool) (applysetup.Report, error), restart func()) func() error {
	socket, err := config.InstallerSocket(dataDir)
	if err != nil {
		fatal("Installer IPC unavailable: %v", err)
	}
	if err := keyfile.RequireTrustedAncestry(filepath.Dir(socket)); err != nil {
		lg.Log(ctx, installerSetupOff, logging.Err(err), fKeyPath(dataDir))
		return func() error { return nil }
	}
	closeSetup, err := applysetup.StartLocal(ctx, socket, apply, restart)
	if err != nil {
		fatal("Installer IPC unavailable: %v", err)
	}
	return closeSetup
}

// runDeposit seals and delivers one capsule now, for cron or an operator at a shell.
func runDeposit() {
	cfg, err := config.LoadFromEnv()
	if err != nil {
		fatal("Failed to load configuration: %v", err)
	}
	ctx := context.Background()
	st, err := store.Open(ctx, cfg.Database)
	if err != nil {
		fatal("DB error: %v", err)
	}
	defer st.Close()

	res, err := deposit(ctx, cfg, st)
	recordRun(ctx, st, "cli", res, err)
	if err != nil {
		fatal("Backup: %v", err)
	}
	if res.Receipt != nil {
		log.Printf("✓ Capsule %s deposited at %s; digest %s", res.Manifest.CapsuleID, res.Receipt.DepositedAt.Format(time.RFC3339), res.Receipt.Digest)
	}
}

// deposit is one CLI backup run with the installer's saved backup directory and retention
// applied, as server startup applies them, so it never prunes copies the policy keeps.
func deposit(ctx context.Context, cfg *config.Config, st store.Store) (recoveryclient.Result, error) {
	if err := loadInstallerConfiguration(ctx, cfg, st); err != nil {
		return recoveryclient.Result{}, fmt.Errorf("installer configuration invalid: %w", err)
	}
	return runBackup(ctx, cfg, st)
}

// runAuditVerify walks the whole audit chain against its anchor and exits non-zero when any
// record was altered, reordered or removed. Run it after a restore and whenever the log is
// in doubt; the server only places the tail at start. Opening the store runs pending
// migrations and, right after migration 6, keys a pre-chain log; the verification itself
// writes nothing.
func runAuditVerify() {
	cfg, err := config.LoadFromEnv()
	if err != nil {
		fatal("Failed to load configuration: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	st, err := store.Open(ctx, cfg.Database)
	if err != nil {
		fatal("Failed to open database (%s): %v", cfg.Database.Driver, err)
	}
	defer st.Close()
	status, err := st.Audit().VerifyChain(ctx)
	if err != nil {
		fatal("Audit chain FAILED verification: %v", err)
	}
	fmt.Printf("audit chain verified: %d records, head %s\n", status.Count, status.Head)
}

func runInitAdmin(args []string) {
	fs := flag.NewFlagSet("init-admin", flag.ExitOnError)
	username := fs.String("username", "admin", "Admin username")
	passwordFlag := fs.String("password", "", "Admin password (minimum 12 characters)")
	promote := fs.Bool("promote", false, "Allow making an existing non-admin local account an admin")
	_ = fs.Parse(args)

	if *passwordFlag == "" || len(*passwordFlag) < 12 {
		fatal("Error: -password is required and must be at least 12 characters")
	}

	cfg, err := config.LoadFromEnv()
	if err != nil {
		fatal("Failed to load configuration: %v", err)
	}
	ctx := context.Background()
	st, err := store.Open(ctx, cfg.Database)
	if err != nil {
		fatal("DB error: %v", err)
	}
	defer st.Close()

	hash, err := password.Hash(*passwordFlag)
	if err != nil {
		fatal("Password hashing error: %v", err)
	}

	done, err := initAdmin(ctx, st, *username, hash, *promote)
	if err != nil {
		fatal("Error: %v", err)
	}
	log.Printf("✓ %s", done)
}

// initAdmin creates the local admin, or resets an existing local admin's password. It makes
// an existing non-admin account an admin only when promote is set, so a typo in -username
// cannot silently hand a viewer the keys.
func initAdmin(ctx context.Context, st store.Store, username, hash string, promote bool) (string, error) {
	existing, err := st.Users().GetUserByUsername(ctx, username)
	switch {
	case err == nil && existing.SSOProvider != "local":
		return "", fmt.Errorf("%q signs in through %s; init-admin manages local accounts only", username, existing.SSOProvider)
	case err == nil && existing.Role != store.RoleAdmin && !promote:
		return "", fmt.Errorf("%q is a %s account; pass -promote to make it an administrator", username, existing.Role)
	case err == nil:
		if err := st.Users().ResetAdminPassword(ctx, existing.ID, hash); err != nil {
			return "", fmt.Errorf("failed to update admin: %w", err)
		}
		if existing.Role != store.RoleAdmin {
			return fmt.Sprintf("User %q promoted to admin and password reset", username), nil
		}
		return fmt.Sprintf("Admin user %q password successfully reset", username), nil
	case !errors.Is(err, store.ErrNotFound):
		return "", fmt.Errorf("DB error: %w", err)
	}

	user := &store.User{
		ID:                 fmt.Sprintf("usr_%s", crypto.RandomHex(12)),
		Username:           username,
		DisplayName:        "Administrator",
		PasswordHash:       hash,
		Role:               store.RoleAdmin,
		Status:             "active",
		SSOProvider:        "local",
		MustChangePassword: true,
	}
	if err := st.Users().CreateUser(ctx, user); err != nil {
		return "", fmt.Errorf("failed to create admin: %w", err)
	}
	return fmt.Sprintf("Admin user %q created successfully", username), nil
}

// collectFiles is what every CLI seal uses; the sealed-only members are safe here and nowhere else.
func collectFiles(ctx context.Context, cfg *config.Config) recoveryclient.Payload {
	payload, err := backup.Collect(ctx, cfg, appversion.String())
	if err != nil {
		fatal("Failed to collect backup files: %v", err)
	}
	return payload
}

func runBackupDrill(args []string) {
	cfg, err := config.LoadFromEnv()
	if err != nil {
		fatal("Failed to load configuration: %v", err)
	}
	ctx := context.Background()
	st, err := store.Open(ctx, cfg.Database)
	if err != nil {
		fatal("DB error: %v", err)
	}
	defer st.Close()

	payload := collectFiles(ctx, cfg)
	result, err := backup.RunDrill(ctx, cfg, payload)
	if err != nil {
		fatal("Drill execution error: %v", err)
	}

	fmt.Printf("\n=== Feature 0: KyBackup Restore Drill Summary ===\n")
	fmt.Printf("Status:   %s\n", map[bool]string{true: "PASSED (OK)", false: "FAILED"}[result.Passed])
	fmt.Printf("Duration: %d ms\n", result.DurationMs)
	for _, check := range result.Checks {
		status := "✓"
		if !check.Passed {
			status = "✗"
		}
		fmt.Printf("  [%s] %s: %s\n", status, check.Name, check.Message)
	}
	fmt.Println("==================================================")
	if !result.Passed {
		os.Exit(1) // so cron and scripts see a failed drill as a failure
	}
}

func runExportCapsule(args []string) {
	fs := flag.NewFlagSet("export-capsule", flag.ExitOnError)
	out := fs.String("out", "", "output path (default <capsule-id>.kycap in the current directory)")
	_ = fs.Parse(args)

	cfg, err := config.LoadFromEnv()
	if err != nil {
		fatal("Failed to load configuration: %v", err)
	}
	ctx := context.Background()
	st, err := store.Open(ctx, cfg.Database)
	if err != nil {
		fatal("DB error: %v", err)
	}
	defer st.Close()

	key, err := recoveryclient.LoadRecoveryKey(cfg.Database.DataDir, backup.Settings(ctx, st.Settings()))
	if err != nil {
		fatal("Recovery key: %v", err)
	}
	raw, m, err := recoveryclient.Seal(collectFiles(ctx, cfg), key)
	if err != nil {
		fatal("Seal: %v", err)
	}
	path := *out
	if path == "" {
		path = recoveryclient.FilenameSafe(m.CapsuleID) + ".kycap"
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		fatal("Write: %v", err)
	}
	log.Printf("✓ Capsule %s sealed to recovery key %s, written to %s (%d bytes)", m.CapsuleID, m.RecoveryKeyID, path, len(raw))
}

// restore is the product-side half of the ceremony, owned by the lib: k custodian shares
// combined, used once, dropped; a capsule from another service refused before the key is
// touched; the authenticated manifest printed for comparison with KyRecovery's record.
func restore(capsulePath, targetDir, expectService string, shares []string, stdout io.Writer) error {
	if err := recoveryclient.Restore(capsulePath, targetDir, expectService, shares, stdout); err != nil {
		return err
	}
	if _, err := backup.JoinDatabase(targetDir, true); err != nil {
		return err
	}
	return scheduleOff(filepath.Join(targetDir, "data", "kypulse.db"), stdout)
}

// scheduleOff turns scheduled deposits off in a restored database: the copy would
// otherwise deposit as the original service, maybe while that one is still running.
func scheduleOff(dbPath string, stdout io.Writer) error {
	if _, err := os.Stat(dbPath); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	abs, err := filepath.Abs(dbPath) // a relative path would read as file://<authority>/...
	if err != nil {
		return err
	}
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: filepath.ToSlash(abs)}).String())
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO server_settings (key, value, updated_at) VALUES ('backup_interval_sec', '0', ?)
ON CONFLICT (key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`, time.Now().UTC()); err != nil {
		return fmt.Errorf("turn scheduled deposits off in the restored database: %w", err)
	}
	// The old server's last scheduled failure says nothing about this one.
	if _, err := db.Exec(`DELETE FROM server_settings WHERE key = ?`, backup.LastRunErrorKey); err != nil {
		return fmt.Errorf("clear the old backup error in the restored database: %w", err)
	}
	fmt.Fprintln(stdout, "Scheduled deposits are off on the restored server. Turn them on under Backup once it is the server in service.")
	return nil
}

// stdinIsTerminal reports whether a human is typing, so a pipeline gets no stray prompt.
func stdinIsTerminal() bool {
	st, err := os.Stdin.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

func runRestore(args []string) {
	fs := flag.NewFlagSet("restore", flag.ExitOnError)
	capsulePath := fs.String("capsule", "", "path to the .kycap file")
	target := fs.String("to", "", "empty directory to restore into")
	service := fs.String("service", "", "expected service name (default: $KYPULSE_APP_NAME)")
	fs.Usage = func() {
		fmt.Fprint(os.Stderr, "Usage: kypulse restore -capsule <file.kycap> -to <dir> [-service <name>]\n\n"+
			"Custodian shares are read from stdin, one ky2-... share per line, and never from\n"+
			"the command line: argv is world-readable and lands in shell history.\n\n")
		fs.PrintDefaults()
	}
	_ = fs.Parse(args)
	if *capsulePath == "" || *target == "" {
		fs.Usage()
		os.Exit(2)
	}
	if *service == "" {
		// Not config.LoadFromEnv: it mints <DataDir>/encryption.key as a side effect, and a
		// recovery host has no business growing a key of its own mid-ceremony.
		*service = os.Getenv("KYPULSE_APP_NAME")
	}
	if *service == "" {
		*service = config.DefaultAppName
	}
	if *service == "" {
		fatal("Error: -service is required when KYPULSE_APP_NAME is not set")
	}

	if stdinIsTerminal() {
		fmt.Fprintln(os.Stderr, "Paste custodian shares, one per line, then Ctrl-D:")
	}
	shares, err := recoveryclient.ReadShares(os.Stdin)
	if err != nil {
		fatal("Reading shares: %v", err)
	}
	if len(shares) == 0 {
		fatal("Error: no custodian shares on stdin")
	}
	if err := restore(*capsulePath, *target, *service, shares, os.Stdout); err != nil {
		fatal("Restore failed: %v", err)
	}
}
