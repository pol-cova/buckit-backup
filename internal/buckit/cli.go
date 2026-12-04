package buckit

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"
)

func Command(version string) *cobra.Command {
	var o Overrides
	root := &cobra.Command{
		Use: "buckit", Short: "Back up databases directly to your storage",
		Version: version, SilenceUsage: true, SilenceErrors: true,
	}
	flags := root.PersistentFlags()
	flags.StringVar(&o.config, "config", "", "config file path")
	flags.StringVar(&o.job, "job", "", "job name (also scopes retention)")
	flags.StringVar(&o.db, "db", "", "database engine")
	flags.StringVar(&o.from, "from", "", "database URL or SQLite path (keep passwords out of command arguments)")
	flags.StringVar(&o.to, "target", "", "backup storage URL")
	flags.StringVar(&o.googleClientID, "google-client-id", "", "override the built-in Google device client ID")
	flags.StringVar(&o.googleClientSecret, "google-client-secret", "", "override the Google device client secret (prefer BUCKIT_GOOGLE_CLIENT_SECRET)")

	withTarget := func(action func(*cobra.Command, []string, Settings, Target) error) func(*cobra.Command, []string) error {
		return func(cmd *cobra.Command, args []string) error {
			s, err := load(o)
			if err != nil {
				return err
			}
			target, err := openTarget(cmd.Context(), s)
			if err != nil {
				return err
			}
			defer target.Close()
			return action(cmd, args, s, target)
		}
	}
	init := initCommand(&o, version)
	backup := &cobra.Command{
		Use: "backup", Short: "Stream and save one database snapshot", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := load(o)
			if err != nil {
				return err
			}
			return performBackup(cmd.Context(), s, version, cmd.OutOrStdout())
		},
	}
	list := &cobra.Command{
		Use: "list", Short: "List completed backups", Args: cobra.NoArgs,
		RunE: withTarget(func(cmd *cobra.Command, _ []string, s Settings, t Target) error {
			records, err := manifests(cmd.Context(), t, s.Job)
			if err != nil {
				return err
			}
			for _, m := range records {
				fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\t%s\t%d bytes\n", m.ID, m.Engine, m.Database, m.Size)
			}
			return nil
		}),
	}
	var verifyIdentity, scratch string
	verify := &cobra.Command{
		Use: "verify [id|latest]", Short: "Check the digest, encryption and compression", Args: cobra.MaximumNArgs(1),
		RunE: withTarget(func(cmd *cobra.Command, args []string, s Settings, t Target) error {
			id := "latest"
			if len(args) > 0 {
				id = args[0]
			}
			m, err := selectManifest(cmd.Context(), t, s.Job, id)
			if err != nil {
				return err
			}
			if scratch == "" {
				err = decode(cmd.Context(), t, m, s, verifyIdentity, io.Discard)
			} else if scratch == s.From || scratch == s.MongoURI {
				return errors.New("provide a separate, empty scratch database")
			} else {
				err = restore(cmd.Context(), t, m, s, verifyIdentity, "", scratch)
			}
			if err == nil {
				fmt.Fprintf(cmd.OutOrStdout(), "Verified %s (%d bytes; SHA-256 matches)\n", m.ID, m.Size)
			}
			return err
		}),
	}
	verify.Flags().StringVar(&verifyIdentity, "identity", "", "private age identity file")
	verify.Flags().StringVar(&scratch, "restore-test", "", "also import into a separate, empty scratch database URL")
	var output, restoreIdentity, destination string
	recover := &cobra.Command{
		Use: "restore <id|latest>", Short: "Restore a verified backup to a file or empty database", Args: cobra.ExactArgs(1),
		RunE: withTarget(func(cmd *cobra.Command, args []string, s Settings, t Target) error {
			if output == "" && destination == "" {
				return errors.New("specify --output for a file, or --to for an empty destination database")
			}
			m, err := selectManifest(cmd.Context(), t, s.Job, args[0])
			if err != nil {
				return err
			}
			if err := restore(cmd.Context(), t, m, s, restoreIdentity, output, destination); err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), "Restored", m.ID)
			return nil
		}),
	}
	recover.Flags().StringVar(&output, "output", "", "unpacked dump path (must not exist)")
	recover.Flags().StringVar(&destination, "to", "", "empty destination database URL or fresh SQLite file")
	recover.Flags().StringVar(&restoreIdentity, "identity", "", "private age identity file")
	var dry bool
	pruneCmd := &cobra.Command{
		Use: "prune", Short: "Apply the retention policy to completed backups", Args: cobra.NoArgs,
		RunE: withTarget(func(cmd *cobra.Command, _ []string, s Settings, t Target) error {
			return prune(cmd.Context(), t, s, dry, cmd.OutOrStdout())
		}),
	}
	pruneCmd.Flags().BoolVar(&dry, "dry-run", false, "print what would expire without deleting")
	for _, command := range []*cobra.Command{init, backup, list, verify, pruneCmd} {
		command.Flags().StringVar(&o.to, "to", "", "backup storage URL (alias for --target)")
	}
	status := &cobra.Command{
		Use: "status", Short: "Show the last run and next scheduled backup", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := load(o)
			if err != nil {
				return err
			}
			return showStatus(s, cmd.OutOrStdout())
		},
	}
	root.AddCommand(init, backup, list, verify, recover, pruneCmd, status, scheduleCommand(&o, version), remoteCommand(&o, version))
	return root
}

func scheduleCommand(o *Overrides, version string) *cobra.Command {
	parent := &cobra.Command{Use: "schedule", Short: "Install or remove an automatic backup schedule"}
	var backend string
	install := &cobra.Command{Use: "install", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		s, err := load(*o)
		if err != nil {
			return err
		}
		return scheduleInstall(cmd.Context(), s, backend, cmd.OutOrStdout())
	}}
	install.Flags().StringVar(&backend, "backend", "auto", "scheduler: auto, systemd or cron")
	parent.AddCommand(install, &cobra.Command{Use: "remove", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		s, err := load(*o)
		if err != nil {
			return err
		}
		if err := scheduleRemove(cmd.Context(), s); err != nil {
			return err
		}
		fmt.Fprintln(cmd.OutOrStdout(), "Schedule removed")
		return nil
	}}, &cobra.Command{Use: "tick", Hidden: true, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		s, err := load(*o)
		if err != nil {
			return err
		}
		window, err := cronExpression(s.Schedule)
		if err != nil {
			return err
		}
		minute := time.Now().Truncate(time.Minute)
		if window.Next(minute.Add(-time.Second)).Equal(minute) {
			return performBackup(cmd.Context(), s, version, cmd.OutOrStdout())
		}
		return nil
	}}, &cobra.Command{Use: "logs", Short: "Show scheduler output", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		s, err := load(*o)
		if err != nil {
			return err
		}
		mode, err := os.ReadFile(statePath(s, "schedule"))
		if err != nil {
			return errors.New("no scheduler is installed")
		}
		if string(mode) == "systemd" {
			args := []string{"-u", scheduleID(s) + ".service", "-n", "50", "--no-pager"}
			if os.Geteuid() != 0 {
				args = append([]string{"--user"}, args...)
			}
			journal := exec.CommandContext(cmd.Context(), "journalctl", args...)
			journal.Stdout, journal.Stderr = cmd.OutOrStdout(), cmd.ErrOrStderr()
			return journal.Run()
		}
		log, err := os.Open(statePath(s, "log"))
		if errors.Is(err, os.ErrNotExist) {
			fmt.Fprintln(cmd.OutOrStdout(), "No scheduled run has logged output yet.")
			return nil
		}
		if err != nil {
			return err
		}
		defer log.Close()
		if info, err := log.Stat(); err == nil && info.Size() > 32<<10 {
			_, _ = log.Seek(-(32 << 10), io.SeekEnd)
		}
		_, err = io.Copy(cmd.OutOrStdout(), log)
		return err
	}})
	return parent
}

func initCommand(o *Overrides, version string) *cobra.Command {
	var nonInteractive, noTrial, noInstall, reauthorizeDrive bool
	var schedule, mode, compression string
	var policy Policy
	cmd := &cobra.Command{Use: "init", Short: "Configure a job, run a trial backup and install its schedule", Args: cobra.NoArgs}
	flags := cmd.Flags()
	flags.BoolVar(&nonInteractive, "non-interactive", false, "use flags and environment; do not prompt")
	flags.BoolVar(&noTrial, "no-trial", false, "write configuration without accessing the database or storage")
	flags.BoolVar(&noInstall, "no-install", false, "save schedule without installing it")
	flags.BoolVar(&reauthorizeDrive, "reauthorize-drive", false, "authorize Google Drive again, even with --no-trial")
	flags.StringVar(&schedule, "schedule", "", "local five-field cron expression")
	flags.StringVar(&mode, "encryption", "", "recipient, passphrase or none")
	flags.StringVar(&compression, "compression", "", "zstd (default) or gzip")
	flags.IntVar(&policy.Last, "keep-last", 0, "keep the most recent N")
	flags.IntVar(&policy.Daily, "daily", 0, "keep one backup per day for N days with backups")
	flags.IntVar(&policy.Weekly, "weekly", 0, "keep one backup per ISO week for N weeks with backups")
	flags.IntVar(&policy.Monthly, "monthly", 0, "keep one backup per month for N months with backups")
	flags.IntVar(&policy.MaxAgeDays, "max-age-days", 0, "age limit in days (never deletes the newest intact backup)")
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		initOptions := *o
		initOptions.initDefaults = !nonInteractive
		s, err := load(initOptions)
		if err != nil {
			return err
		}
		if flags.Changed("schedule") {
			s.Schedule = schedule
		}
		if flags.Changed("encryption") {
			s.Encryption = mode
		}
		if flags.Changed("compression") {
			s.Compression = compression
		}
		for name, value := range map[string]struct {
			dest *int
			n    int
		}{"keep-last": {&s.Retention.Last, policy.Last}, "daily": {&s.Retention.Daily, policy.Daily},
			"weekly": {&s.Retention.Weekly, policy.Weekly}, "monthly": {&s.Retention.Monthly, policy.Monthly},
			"max-age-days": {&s.Retention.MaxAgeDays, policy.MaxAgeDays}} {
			if flags.Changed(name) {
				*value.dest = value.n
			}
		}
		if !nonInteractive {
			if err := runWizard(cmd.InOrStdin(), cmd.OutOrStdout(), &s); err != nil {
				return err
			}
		}
		switch s.DB {
		case "postgres", "mysql", "mariadb", "mongo", "sqlite":
		default:
			return errors.New("choose a database and target using --db and --to or run interactive buckit init")
		}
		if s.To == "" {
			return errors.New("choose storage with --to")
		}
		if err := s.separateSecrets(); err != nil {
			return err
		}
		if s.Encryption == "none" {
			s.Encryption, s.Recipient, s.Passphrase = "", "", ""
		}
		if _, err := backupRecipient(s); err != nil {
			return err
		}
		if s.Compression != "zstd" && s.Compression != "gzip" {
			return errors.New("compression must be zstd or gzip")
		}
		if err := s.Retention.valid(); err != nil {
			return err
		}
		if s.Schedule != "" {
			if _, err := cronExpression(s.Schedule); err != nil {
				return err
			}
		}
		isDrive := strings.HasPrefix(s.To, "gdrive://")
		if reauthorizeDrive && !isDrive {
			return errors.New("--reauthorize-drive requires a gdrive:// target")
		}
		if isDrive && (reauthorizeDrive || (!noTrial && s.DriveRefresh == "")) {
			if err := deviceLogin(cmd.Context(), &s, cmd.OutOrStdout()); err != nil {
				return err
			}
		}
		if !noTrial {
			trial := s
			trial.Retention = Policy{}
			if err := performBackup(cmd.Context(), trial, version, cmd.OutOrStdout()); err != nil {
				return fmt.Errorf("trial backup: %w", err)
			}
		}
		if err := writeYAML(companion(s.path, "secrets.yaml"), s.Secrets); err != nil {
			return err
		}
		if err := writeYAML(s.path, s.Config); err != nil {
			return err
		}
		fmt.Fprintln(cmd.OutOrStdout(), "Saved configuration to", s.path)
		if s.Schedule != "" && !noInstall && !noTrial {
			if runtime.GOOS == "windows" && !nonInteractive && !flags.Changed("schedule") {
				fmt.Fprintln(cmd.OutOrStdout(), "Schedule saved; use Windows Task Scheduler to run buckit backup.")
				return nil
			}
			return scheduleInstall(cmd.Context(), s, "auto", cmd.OutOrStdout())
		}
		return nil
	}
	return cmd
}

func runWizard(input io.Reader, output io.Writer, s *Settings) error {
	reader := bufio.NewReader(input)
	ask := func(label string, value *string, secret bool) error {
		defaultLabel := *value
		if secret && defaultLabel != "" {
			defaultLabel = "set"
		}
		if defaultLabel != "" {
			fmt.Fprintf(output, "%s [%s]: ", label, defaultLabel)
		} else {
			fmt.Fprint(output, label+": ")
		}
		var data string
		var err error
		if file, ok := input.(*os.File); ok && secret && term.IsTerminal(int(file.Fd())) {
			var raw []byte
			raw, err = term.ReadPassword(int(file.Fd()))
			fmt.Fprintln(output)
			data = string(raw)
		} else {
			data, err = reader.ReadString('\n')
			data = strings.TrimSuffix(strings.TrimSuffix(data, "\n"), "\r")
		}
		if err == io.EOF {
			return errors.New("wizard input ended; use --non-interactive with flags/environment")
		}
		if err == nil && data != "" {
			if !secret {
				data = strings.TrimSpace(data)
			}
			*value = data
		}
		return err
	}
	if err := ask("Database (sqlite, postgres, mysql, mariadb, mongo)", &s.DB, false); err != nil {
		return err
	}
	if err := s.separateSecrets(); err != nil {
		return err
	}
	switch s.DB {
	case "sqlite":
		if err := ask("Path to the SQLite database", &s.From, false); err != nil {
			return err
		}
	case "mongo":
		if err := ask("MongoDB connection URI", &s.MongoURI, true); err != nil {
			return err
		}
	case "postgres", "mysql", "mariadb":
		if err := ask("Connection URL (for example postgres://user@host:5432/database)", &s.From, true); err != nil {
			return err
		}
		if err := ask("Database password (optional if using existing client credentials)", &s.DBPassword, true); err != nil {
			return err
		}
	default:
		return errors.New("unknown database engine")
	}
	if err := ask("Storage (Google Drive or a URL: file://, gdrive://, gs://, s3://, r2://, b2://, wasabi://, spaces://, minio://, sftp://)", &s.To, false); err != nil {
		return err
	}
	if strings.EqualFold(s.To, "Google Drive") {
		s.To = "gdrive://"
	}
	scheme, _, _ := strings.Cut(s.To, ":")
	switch scheme {
	case "gdrive":
		if s.To == "gdrive://" {
			choice := "1"
			if err := ask("Drive folder: 1) New or existing Buckit Backups folder  2) Choose an existing folder", &choice, false); err != nil {
				return err
			}
			switch choice {
			case "1":
			case "2":
				fmt.Fprintf(output, "Open %s, sign in with the same Google account, and choose a folder.\n", googlePickerURL)
				var folder string
				if err := ask("Paste the folder ID from the picker", &folder, false); err != nil {
					return err
				}
				if !driveID.MatchString(folder) {
					return errors.New("paste the folder ID from the picker, not a public sharing link")
				}
				s.To += folder
			default:
				return errors.New("choose Drive folder option 1 or 2")
			}
		}
	case "gs":
		if err := ask("Service account JSON path (optional, defaults to Google ADC)", &s.GCSFile, false); err != nil {
			return err
		}
	case "s3", "r2", "b2", "wasabi", "spaces", "minio":
		if scheme == "r2" {
			if err := ask("Cloudflare account ID (or configure an explicit endpoint)", &s.R2Account, false); err != nil {
				return err
			}
		}
		if err := ask("S3 region (optional for AWS/R2, required for B2/Wasabi/Spaces presets)", &s.Region, false); err != nil {
			return err
		}
		if err := ask("Custom HTTPS S3 endpoint (optional except for MinIO)", &s.Endpoint, false); err != nil {
			return err
		}
		if err := ask("S3 access key (optional when already configured in AWS credentials)", &s.S3Key, true); err != nil {
			return err
		}
		if err := ask("S3 secret key", &s.S3Secret, true); err != nil {
			return err
		}
	case "sftp":
		if err := ask("SSH private key path (optional when using ssh-agent)", &s.SSHKey, false); err != nil {
			return err
		}
	}
	if err := ask("Schedule, five cron fields (enter - for manual backups only)", &s.Schedule, false); err != nil {
		return err
	}
	if s.Schedule == "-" {
		s.Schedule = ""
	}
	if p := s.Retention; p.Daily != 0 || p.Weekly != 0 || p.Monthly != 0 {
		fmt.Fprintf(output, "Retention: %d daily, %d weekly, %d monthly backup buckets.\n", p.Daily, p.Weekly, p.Monthly)
	}
	keep := fmt.Sprint(s.Retention.Last)
	if err := ask("Keep the latest N backups (0 disables this rule)", &keep, false); err != nil {
		return err
	}
	if n, err := fmt.Sscan(keep, &s.Retention.Last); err != nil || n != 1 {
		return errors.New("keep count must be a whole number")
	}
	if err := ask("Encryption (none, recipient or passphrase)", &s.Encryption, false); err != nil {
		return err
	}
	switch s.Encryption {
	case "", "none":
	case "recipient":
		if err := ask("Public age recipient", &s.Recipient, false); err != nil {
			return err
		}
	case "passphrase":
		if err := ask("Backup passphrase", &s.Passphrase, true); err != nil {
			return err
		}
	default:
		return errors.New("invalid encryption mode")
	}
	return nil
}
