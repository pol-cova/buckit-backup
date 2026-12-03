package buckit

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/gofrs/flock"
	"github.com/robfig/cron/v3"
)

type runStatus struct {
	Started  time.Time `yaml:"started"`
	Finished time.Time `yaml:"finished"`
	ID       string    `yaml:"backup_id,omitempty"`
	Error    string    `yaml:"error,omitempty"`
}

func statePath(s Settings, suffix string) string { return companion(s.path, s.Job+"."+suffix) }

func performBackup(ctx context.Context, s Settings, version string, out io.Writer) (err error) {
	if err := s.Retention.valid(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	lock := flock.New(statePath(s, "lock"))
	locked, err := lock.TryLock()
	if err != nil {
		return err
	}
	if !locked {
		return errors.New("a backup for this job is already running")
	}
	defer lock.Close()
	state := runStatus{Started: time.Now().UTC()}
	if err := writeYAML(statePath(s, "status.yaml"), state); err != nil {
		return err
	}
	defer func() {
		state.Finished = time.Now().UTC()
		if err != nil {
			state.Error = err.Error()
			failureWebhook(s)
		}
		err = errors.Join(err, writeYAML(statePath(s, "status.yaml"), state))
	}()
	target, err := openTarget(ctx, s)
	if err != nil {
		return err
	}
	defer target.Close()
	record, err := createBackup(ctx, s, target, version)
	if err != nil {
		return err
	}
	state.ID = record.ID
	fmt.Fprintf(out, "Saved %s (%d bytes; SHA-256 %s)\n", record.ID, record.Size, record.SHA256)
	if err := prune(ctx, target, s, false, out); err != nil {
		return fmt.Errorf("backup saved, retention failed: %w", err)
	}
	return nil
}

func failureWebhook(s Settings) {
	endpoint, err := url.Parse(s.Webhook)
	if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" || endpoint.User != nil {
		return
	}
	message := "Buckit backup failed for job " + s.Job + ". Run buckit status on the backup host."
	payload := map[string]string{"text": message}
	if strings.HasPrefix(endpoint.Path, "/api/webhooks/") {
		payload = map[string]string{"content": message}
	}
	data, _ := json.Marshal(payload)
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	if resp, err := client.Post(endpoint.String(), "application/json", bytes.NewReader(data)); err == nil {
		_ = resp.Body.Close()
	}
}

func cronExpression(value string) (cron.Schedule, error) {
	if len(strings.Fields(value)) != 5 || strings.ContainsAny(value, "\r\n%") {
		return nil, errors.New("schedule must be a five-field cron expression, e.g. 0 2 * * *")
	}
	schedule, err := cron.ParseStandard(value)
	if err != nil {
		return nil, errors.New("invalid cron expression")
	}
	return schedule, nil
}

func showStatus(s Settings, out io.Writer) error {
	var state runStatus
	if err := readYAML(statePath(s, "status.yaml"), &state); err != nil {
		return err
	}
	if state.Started.IsZero() {
		fmt.Fprintln(out, "Last run: none")
	} else if state.Finished.IsZero() {
		fmt.Fprintf(out, "Last run: %s (running or interrupted)\n", state.Started.Format(time.RFC3339))
	} else if state.Error != "" {
		fmt.Fprintf(out, "Last run: %s (failed: %s)\n", state.Finished.Format(time.RFC3339), state.Error)
	} else {
		fmt.Fprintf(out, "Last run: %s (saved %s)\n", state.Finished.Format(time.RFC3339), state.ID)
	}
	installed, err := os.ReadFile(statePath(s, "schedule"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if len(installed) == 0 {
		fmt.Fprintln(out, "Next run: not installed")
		return nil
	}
	next, err := cronExpression(s.Schedule)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Next run: %s (%s)\n", next.Next(time.Now()).Format(time.RFC3339), installed)
	return nil
}

func scheduleID(s Settings) string {
	hash := sha256.Sum256([]byte(s.path + "\x00" + s.Job))
	return fmt.Sprintf("buckit-%x", hash[:8])
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }

func scheduleInstall(ctx context.Context, s Settings, backend string, out io.Writer) error {
	if _, err := cronExpression(s.Schedule); err != nil {
		return err
	}
	if _, err := os.Stat(s.path); err != nil {
		return errors.New("run buckit init before installing a schedule")
	}
	if runtime.GOOS == "windows" {
		return errors.New("automatic scheduling requires systemd or cron; use Windows Task Scheduler with buckit backup")
	}
	binary, err := os.Executable()
	if err != nil {
		return err
	}
	if strings.ContainsAny(binary+s.path+os.Getenv("PATH"), "\r\n") {
		return errors.New("schedule paths must not contain line breaks")
	}
	previous, _ := os.ReadFile(statePath(s, "schedule"))
	if backend == "" || backend == "auto" {
		if enableSystemd(ctx) {
			backend = "systemd"
		} else {
			backend = "cron"
		}
	}
	if len(previous) != 0 && string(previous) != backend {
		if err := scheduleRemove(ctx, s); err != nil {
			return err
		}
	}
	switch backend {
	case "systemd":
		if err := installSystemd(ctx, s, binary); err != nil {
			return err
		}
	case "cron":
		if err := updateCrontab(ctx, s, binary); err != nil {
			return err
		}
	default:
		return errors.New("scheduler must be auto, systemd or cron")
	}
	if err := writePrivate(statePath(s, "schedule"), []byte(backend)); err != nil {
		return err
	}
	fmt.Fprintf(out, "Installed %s schedule: %s\n", backend, s.Schedule)
	return nil
}

func scheduleRemove(ctx context.Context, s Settings) error {
	path := statePath(s, "schedule")
	backend, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	switch string(backend) {
	case "systemd":
		if err := removeSystemd(ctx, s); err != nil {
			return err
		}
	case "cron":
		if err := updateCrontab(ctx, s, ""); err != nil {
			return err
		}
	default:
		return errors.New("unknown installed scheduler")
	}
	return os.Remove(path)
}

func control(ctx context.Context, args ...string) error {
	if os.Geteuid() != 0 {
		args = append([]string{"--user"}, args...)
	}
	return exec.CommandContext(ctx, "systemctl", args...).Run()
}

func enableSystemd(ctx context.Context) bool {
	return runtime.GOOS == "linux" && control(ctx, "show-environment") == nil
}

func systemdDir() (string, error) {
	if os.Geteuid() == 0 {
		return "/etc/systemd/system", nil
	}
	path, err := os.UserConfigDir()
	return filepath.Join(path, "systemd", "user"), err
}

func systemdArg(s string) string {
	return strconv.Quote(strings.NewReplacer("%", "%%", "$", "$$").Replace(s))
}

func installSystemd(ctx context.Context, s Settings, binary string) error {
	dir, err := systemdDir()
	if err != nil {
		return err
	}
	name := scheduleID(s)
	service := fmt.Sprintf("[Unit]\nDescription=Buckit backup scheduler\n[Service]\nType=oneshot\nEnvironment=%s\nExecStart=%s --config %s schedule tick\n",
		systemdArg("PATH="+os.Getenv("PATH")), systemdArg(binary), systemdArg(s.path))
	timer := "[Unit]\nDescription=Buckit backup timer\n[Timer]\nOnCalendar=*-*-* *:*:00\nAccuracySec=1s\n[Install]\nWantedBy=timers.target\n"
	if err := writePrivate(filepath.Join(dir, name+".service"), []byte(service)); err != nil {
		return err
	}
	if err := writePrivate(filepath.Join(dir, name+".timer"), []byte(timer)); err != nil {
		return err
	}
	if err := control(ctx, "daemon-reload"); err != nil {
		return fmt.Errorf("reload systemd: %w", err)
	}
	return control(ctx, "enable", "--now", name+".timer")
}

func removeSystemd(ctx context.Context, s Settings) error {
	dir, err := systemdDir()
	if err != nil {
		return err
	}
	name := scheduleID(s)
	if err := control(ctx, "disable", "--now", name+".timer"); err != nil {
		return err
	}
	for _, ext := range []string{".service", ".timer"} {
		if err := os.Remove(filepath.Join(dir, name+ext)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return control(ctx, "daemon-reload")
}

func updateCrontab(ctx context.Context, s Settings, binary string) error {
	cmd := exec.CommandContext(ctx, "crontab", "-l")
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	data, err := cmd.CombinedOutput()
	if err != nil && !strings.Contains(string(data), "no crontab for ") {
		return fmt.Errorf("read crontab (install cron if missing): %w", err)
	}
	var lines []string
	marker := "# " + scheduleID(s)
	if err == nil {
		for _, line := range strings.Split(strings.TrimRight(string(data), "\n"), "\n") {
			if line != "" && !strings.HasSuffix(line, marker) {
				lines = append(lines, line)
			}
		}
	}
	if binary != "" {
		args := []string{binary, "--config", s.path, "backup"}
		for i := range args {
			args[i] = shellQuote(args[i])
		}
		log := statePath(s, "log")
		line := "umask 077; PATH=" + shellQuote(os.Getenv("PATH")) + " " + strings.Join(args, " ") + " >>" + shellQuote(log) + " 2>&1"
		lines = append(lines, s.Schedule+" "+strings.ReplaceAll(line, "%", "\\%")+" "+marker)
	}
	write := exec.CommandContext(ctx, "crontab", "-")
	write.Stdin = strings.NewReader(strings.Join(lines, "\n") + "\n")
	return write.Run()
}
