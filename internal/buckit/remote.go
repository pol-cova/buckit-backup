package buckit

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

const releaseBase = "https://github.com/pol-cova/buckit-backup/releases"

type remoteAgent struct {
	Host       string `yaml:"host"`
	Port       int    `yaml:"port"`
	KnownHosts string `yaml:"known_hosts,omitempty"`
}

type agentInventory map[string]remoteAgent

var remoteDestination = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]*@[A-Za-z0-9][A-Za-z0-9_.:-]*$`)

func (r remoteAgent) ssh(ctx context.Context, line string, stdin io.Reader, out, stderr io.Writer) error {
	args := []string{"-T", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes", "-o", "ConnectTimeout=15", "-p", strconv.Itoa(r.Port)}
	if r.KnownHosts != "" {
		args = append(args, "-o", "UserKnownHostsFile="+r.KnownHosts)
	}
	args = append(args, "--", r.Host, line)
	cmd := exec.CommandContext(ctx, "ssh", args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, out, stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("SSH to %s failed: %w", r.Host, err)
	}
	return nil
}

func remoteDir(name string) string { return "$HOME/.config/buckit/agents/" + name }

func remoteRun(name, args string) string {
	dir := remoteDir(name)
	return "\"" + dir + "/buckit\" --config \"" + dir + "/config.yaml\" " + args
}

func (r remoteAgent) upload(ctx context.Context, name, file string, mode int, content io.Reader, stderr io.Writer) error {
	dir := remoteDir(name)
	destination := dir + "/" + file
	temp := destination + ".partial-" + newID()
	cmd := fmt.Sprintf("umask 077; mkdir -p \"%s\" && cat > \"%s\" && chmod %o \"%s\" && mv -f \"%s\" \"%s\"", dir, temp, mode, temp, temp, destination)
	return r.ssh(ctx, cmd, content, io.Discard, stderr)
}

func installRemote(ctx context.Context, r remoteAgent, name string, s Settings, version, binary, backend string, out, stderr io.Writer) error {
	var host bytes.Buffer
	if err := r.ssh(ctx, "uname -s; uname -m", nil, &host, stderr); err != nil {
		return err
	}
	fields := strings.Fields(host.String())
	if len(fields) != 2 {
		return errors.New("could not detect remote OS and architecture")
	}
	platform := strings.ToLower(fields[0])
	arch := map[string]string{"x86_64": "amd64", "amd64": "amd64", "aarch64": "arm64", "arm64": "arm64"}[fields[1]]
	if (platform != "linux" && platform != "darwin") || arch == "" {
		return errors.New("remote agent installation supports Linux and macOS on amd64 or arm64")
	}
	var executable io.ReadCloser
	if binary != "" || (platform == runtime.GOOS && arch == runtime.GOARCH) {
		if binary == "" {
			var err error
			binary, err = os.Executable()
			if err != nil {
				return err
			}
		}
		var err error
		executable, err = os.Open(binary)
		if err != nil {
			return err
		}
	} else {
		data, err := releaseBinary(ctx, version, platform, arch)
		if err != nil {
			return err
		}
		executable = io.NopCloser(bytes.NewReader(data))
	}
	defer executable.Close()
	if s.DB == "" || (s.From == "" && s.MongoURI == "") || s.To == "" {
		return errors.New("configure the remote database and destination first, using init --no-trial or --config")
	}
	if err := s.separateSecrets(); err != nil {
		return err
	}
	if _, err := cronExpression(s.Schedule); err != nil {
		return err
	}
	if s.GCSKey == "" && s.GCSFile != "" {
		data, err := os.ReadFile(s.GCSFile)
		if err != nil {
			return err
		}
		s.GCSKey, s.GCSFile = string(data), ""
	}
	if s.SSHPrivate == "" && s.SSHKey != "" {
		data, err := os.ReadFile(s.SSHKey)
		if err != nil {
			return err
		}
		s.SSHPrivate, s.SSHKey = string(data), ""
	}
	var known io.ReadCloser
	if s.KnownHosts != "" {
		var err error
		known, err = os.Open(s.KnownHosts)
		if err != nil {
			return err
		}
		defer known.Close()
		var home bytes.Buffer
		if err := r.ssh(ctx, "printf '%s' \"$HOME\"", nil, &home, stderr); err != nil {
			return err
		}
		if !strings.HasPrefix(home.String(), "/") || strings.ContainsAny(home.String(), "\r\n") {
			return errors.New("could not resolve remote home directory")
		}
		s.KnownHosts = home.String() + "/.config/buckit/agents/" + name + "/known_hosts"
	}
	if err := r.upload(ctx, name, "buckit", 0o700, executable, stderr); err != nil {
		return err
	}
	for _, doc := range []struct {
		name string
		data any
	}{{"config.yaml", s.Config}, {"secrets.yaml", s.Secrets}} {
		data, err := yaml.Marshal(doc.data)
		if err != nil {
			return err
		}
		if err := r.upload(ctx, name, doc.name, 0o600, bytes.NewReader(data), stderr); err != nil {
			return err
		}
	}
	if known != nil {
		if err := r.upload(ctx, name, "known_hosts", 0o600, known, stderr); err != nil {
			return err
		}
	}
	if err := r.ssh(ctx, remoteRun(name, "backup"), nil, out, stderr); err != nil {
		return fmt.Errorf("remote trial backup: %w", err)
	}
	return r.ssh(ctx, remoteRun(name, "schedule install --backend "+shellQuote(backend)), nil, out, stderr)
}

func releaseBinary(ctx context.Context, version, platform, arch string) ([]byte, error) {
	if !regexp.MustCompile(`^v[0-9][0-9A-Za-z.+-]*$`).MatchString(version) {
		return nil, errors.New("cross-platform remote installs need a tagged Buckit release or --binary")
	}
	base := releaseBase + "/download/" + version + "/"
	name := "buckit_" + platform + "_" + arch
	read := func(file string, limit int64) ([]byte, error) {
		req, err := http.NewRequestWithContext(ctx, "GET", base+file, nil)
		if err != nil {
			return nil, err
		}
		client := &http.Client{Timeout: 2 * time.Minute}
		res, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("release asset %s returned HTTP %d", file, res.StatusCode)
		}
		data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
		if int64(len(data)) > limit {
			return nil, errors.New("release asset exceeds size limit")
		}
		return data, err
	}
	sums, err := read("checksums.txt", 64<<10)
	if err != nil {
		return nil, err
	}
	data, err := read(name, 128<<20)
	if err != nil {
		return nil, err
	}
	got := fmt.Sprintf("%x", sha256.Sum256(data))
	for _, line := range strings.Split(string(sums), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[1] == name && fields[0] == got {
			return data, nil
		}
	}
	return nil, errors.New("remote release binary checksum mismatch")
}

func remoteCommand(o *Overrides, version string) *cobra.Command {
	parent := &cobra.Command{Use: "remote", Short: "Manage Buckit jobs on SSH hosts"}
	var name, known, binary, backend string
	var port int
	add := &cobra.Command{Use: "add user@host", Short: "Deploy job, run a trial backup and install its schedule", Args: cobra.ExactArgs(1)}
	add.Flags().StringVar(&name, "name", "", "agent name (defaults to job name)")
	add.Flags().StringVar(&known, "known-hosts", "", "use a specific OpenSSH known_hosts file")
	add.Flags().StringVar(&binary, "binary", "", "use a local prebuilt executable for the remote platform")
	add.Flags().StringVar(&backend, "backend", "auto", "scheduler: auto, systemd or cron")
	add.Flags().IntVar(&port, "port", 22, "SSH port")
	add.RunE = func(cmd *cobra.Command, args []string) error {
		if !remoteDestination.MatchString(args[0]) || port < 1 || port > 65535 {
			return errors.New("use user@host (or user@IP) and a valid --port")
		}
		s, path, inventory, err := remoteSettings(*o)
		if err != nil {
			return err
		}
		if name == "" {
			name = s.Job
		}
		if !jobPattern.MatchString(name) {
			return errors.New("agent name must use lowercase letters, digits and hyphens")
		}
		if _, exists := inventory[name]; exists {
			return fmt.Errorf("agent %s already exists", name)
		}
		if known != "" {
			known, err = filepath.Abs(known)
			if err != nil {
				return err
			}
		}
		agent := remoteAgent{Host: args[0], Port: port, KnownHosts: known}
		if err := installRemote(cmd.Context(), agent, name, s, version, binary, backend, cmd.OutOrStdout(), cmd.ErrOrStderr()); err != nil {
			return err
		}
		inventory[name] = agent
		if err := writeYAML(path, inventory); err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Added remote %s (%s)\n", name, agent.Host)
		return nil
	}
	parent.AddCommand(add, &cobra.Command{Use: "list", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		_, _, inventory, err := remoteSettings(*o)
		if err != nil {
			return err
		}
		names := make([]string, 0, len(inventory))
		for name := range inventory {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s:%d\n", name, inventory[name].Host, inventory[name].Port)
		}
		return nil
	}})
	for sub, operation := range map[string]string{"status": "status", "run": "backup", "logs": "schedule logs", "remove": "schedule remove"} {
		parent.AddCommand(&cobra.Command{Use: sub + " <name>", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			_, path, inventory, err := remoteSettings(*o)
			if err != nil {
				return err
			}
			name := args[0]
			agent, ok := inventory[name]
			if !ok || !jobPattern.MatchString(name) || !remoteDestination.MatchString(agent.Host) {
				return errors.New("unknown SSH agent")
			}
			line := remoteRun(name, operation)
			if sub == "remove" {
				dir := remoteDir(name)
				line += " && rm -rf -- \"" + dir + "\""
			}
			if err := agent.ssh(cmd.Context(), line, nil, cmd.OutOrStdout(), cmd.ErrOrStderr()); err != nil {
				return err
			}
			if sub == "remove" {
				delete(inventory, name)
				return writeYAML(path, inventory)
			}
			return nil
		}})
	}
	return parent
}

func remoteSettings(o Overrides) (Settings, string, agentInventory, error) {
	s, err := load(o)
	path := companion(s.path, "agents.yaml")
	inventory := agentInventory{}
	if err == nil {
		err = readYAML(path, &inventory)
	}
	if inventory == nil {
		inventory = agentInventory{}
	}
	return s, path, inventory, err
}
