package buckit

import (
	"context"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"
)

type sftpTarget struct {
	ssh    *ssh.Client
	client *sftp.Client
	root   string
	socket net.Conn
}

func newSFTP(ctx context.Context, u *url.URL, s Settings) (Target, error) {
	if u.User == nil || u.User.Username() == "" || u.Hostname() == "" || !strings.HasPrefix(u.Path, "/") {
		return nil, errors.New("use sftp://user@host/absolute/path")
	}
	if _, has := u.User.Password(); has {
		return nil, errors.New("SFTP uses a key or SSH agent, not a URL password")
	}
	if s.KnownHosts == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		s.KnownHosts = filepath.Join(home, ".ssh", "known_hosts")
	}
	hostKey, err := knownhosts.New(s.KnownHosts)
	if err != nil {
		return nil, errors.New("set up SSH host trust in known_hosts or BUCKIT_SSH_KNOWN_HOSTS")
	}
	var methods []ssh.AuthMethod
	t := &sftpTarget{root: path.Clean(u.Path)}
	if s.SSHPrivate != "" || s.SSHKey != "" {
		key := []byte(s.SSHPrivate)
		if len(key) == 0 {
			key, err = os.ReadFile(s.SSHKey)
			if err != nil {
				return nil, err
			}
		}
		signer, err := ssh.ParsePrivateKey(key)
		if err != nil {
			return nil, errors.New("cannot read SFTP private key; load a passphrase-protected key into an SSH agent instead")
		}
		methods = append(methods, ssh.PublicKeys(signer))
	}
	if socket := os.Getenv("SSH_AUTH_SOCK"); socket != "" {
		if conn, err := (&net.Dialer{}).DialContext(ctx, "unix", socket); err == nil {
			t.socket = conn
			methods = append(methods, ssh.PublicKeysCallback(agent.NewClient(conn).Signers))
		}
	}
	if len(methods) == 0 {
		return nil, errors.New("set BUCKIT_SSH_KEY or load a key into ssh-agent before using SFTP")
	}
	port := u.Port()
	if port == "" {
		port = "22"
	}
	address := net.JoinHostPort(u.Hostname(), port)
	connect, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	raw, err := (&net.Dialer{}).DialContext(connect, "tcp", address)
	if err != nil {
		t.Close()
		return nil, err
	}
	deadline, _ := connect.Deadline()
	_ = raw.SetDeadline(deadline)
	peer, channels, reqs, err := ssh.NewClientConn(raw, address, &ssh.ClientConfig{
		User: u.User.Username(), Auth: methods, HostKeyCallback: hostKey,
	})
	if err != nil {
		raw.Close()
		t.Close()
		return nil, err
	}
	_ = raw.SetDeadline(time.Time{})
	t.ssh = ssh.NewClient(peer, channels, reqs)
	t.client, err = sftp.NewClient(t.ssh)
	if err != nil {
		t.Close()
		return nil, err
	}
	return t, nil
}

func (t *sftpTarget) Put(ctx context.Context, key string, r io.Reader) error {
	name := path.Join(t.root, key)
	if err := t.client.MkdirAll(path.Dir(name)); err != nil {
		return err
	}
	temp := name + ".partial-" + newID()
	file, err := t.client.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY)
	if err != nil {
		return err
	}
	defer t.client.Remove(temp)
	if err := file.Chmod(0o600); err != nil {
		file.Close()
		return err
	}
	_, copyErr := io.Copy(file, r)
	if err := errors.Join(copyErr, file.Close(), ctx.Err()); err != nil {
		return err
	}
	return t.client.Rename(temp, name)
}

func (t *sftpTarget) Open(_ context.Context, key string) (io.ReadCloser, error) {
	return t.client.Open(path.Join(t.root, key))
}

func (t *sftpTarget) List(_ context.Context, prefix string) ([]string, error) {
	items, err := t.client.ReadDir(path.Join(t.root, prefix))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, item := range items {
		if item.Mode().IsRegular() {
			out = append(out, prefix+item.Name())
		}
	}
	return out, nil
}

func (t *sftpTarget) Delete(_ context.Context, key string) error {
	if err := t.client.Remove(path.Join(t.root, key)); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (t *sftpTarget) Close() error {
	if t.client != nil {
		_ = t.client.Close()
	}
	if t.ssh != nil {
		_ = t.ssh.Close()
	}
	if t.socket != nil {
		_ = t.socket.Close()
	}
	return nil
}
