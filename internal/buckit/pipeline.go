package buckit

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"filippo.io/age"
	"github.com/klauspost/compress/zstd"
)

type Target interface {
	Put(context.Context, string, io.Reader) error
	Open(context.Context, string) (io.ReadCloser, error)
	List(context.Context, string) ([]string, error)
	Delete(context.Context, string) error
	Close() error
}

type Manifest struct {
	ID            string    `json:"id"`
	Job           string    `json:"job"`
	Timestamp     time.Time `json:"created_at"`
	Engine        string    `json:"engine"`
	Database      string    `json:"database"`
	EngineVersion string    `json:"engine_version,omitempty"`
	ToolVersion   string    `json:"tool_version,omitempty"`
	BuckitVersion string    `json:"buckit_version"`
	Compression   string    `json:"compression"`
	Encryption    string    `json:"encryption,omitempty"`
	SHA256        string    `json:"sha256"`
	Size          int64     `json:"size"`
}

var backupID = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}Z-[0-9a-f]{32}$`)

func newID() string {
	var b [16]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (m Manifest) key() string    { return m.Job + "/" + m.ID + ".dump" }
func (m Manifest) marker() string { return m.Job + "/" + m.ID + ".manifest.json" }

type countWriter struct{ size int64 }

func (c *countWriter) Write(p []byte) (int, error) {
	c.size += int64(len(p))
	return len(p), nil
}

func createBackup(ctx context.Context, s Settings, target Target, version string) (Manifest, error) {
	now := time.Now().UTC()
	m := Manifest{
		ID: now.Format("20060102T150405Z") + "-" + newID(), Job: s.Job, Timestamp: now, Engine: s.DB,
		BuckitVersion: version, Compression: s.Compression, Encryption: s.Encryption,
	}
	recipient, err := backupRecipient(s)
	if err != nil {
		return m, err
	}
	if m.Encryption == "" && recipient != nil {
		m.Encryption = "recipient"
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	reader, writer := io.Pipe()
	finished := make(chan struct{})
	var metadata dumpMetadata
	var dumpErr error
	go func() {
		defer close(finished)
		metadata, dumpErr = encode(ctx, s, writer, recipient)
		_ = writer.CloseWithError(dumpErr)
	}()

	hash, n := sha256.New(), &countWriter{}
	uploadErr := target.Put(ctx, m.key(), io.TeeReader(reader, io.MultiWriter(hash, n)))
	_ = reader.Close()
	if uploadErr != nil {
		cancel()
	}
	<-finished
	if dumpErr != nil || uploadErr != nil || n.size == 0 {
		discardUpload(target, m.key())
		if dumpErr != nil && !errors.Is(dumpErr, io.ErrClosedPipe) && !errors.Is(dumpErr, context.Canceled) {
			return m, dumpErr
		}
		if uploadErr != nil {
			return m, fmt.Errorf("upload failed: %w", uploadErr)
		}
		return m, errors.New("could not generate a complete backup")
	}
	m.SHA256, m.Size = hex.EncodeToString(hash.Sum(nil)), n.size
	m.Database, m.EngineVersion, m.ToolVersion = metadata.Database, metadata.EngineVersion, metadata.ToolVersion
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		discardUpload(target, m.key())
		return m, err
	}
	if err := target.Put(ctx, m.marker(), bytes.NewReader(data)); err != nil {
		discardUpload(target, m.marker())
		discardUpload(target, m.key())
		return m, fmt.Errorf("publish manifest: %w", err)
	}
	return m, nil
}

func discardUpload(target Target, key string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = target.Delete(ctx, key)
}

func backupRecipient(s Settings) (age.Recipient, error) {
	switch s.Encryption {
	case "", "recipient":
		if s.Recipient != "" {
			list, err := age.ParseRecipients(strings.NewReader(s.Recipient))
			if err != nil || len(list) != 1 {
				return nil, errors.New("provide exactly one valid age public recipient")
			}
			return list[0], nil
		}
		if s.Encryption == "recipient" {
			return nil, errors.New("set an age public recipient")
		}
		return nil, nil
	case "passphrase":
		if s.Passphrase == "" {
			return nil, errors.New("set BUCKIT_AGE_PASSPHRASE or enter it in init")
		}
		return age.NewScryptRecipient(s.Passphrase)
	default:
		return nil, errors.New("encryption must be recipient, passphrase, or unset")
	}
}

func encode(ctx context.Context, s Settings, output io.Writer, recipient age.Recipient) (dumpMetadata, error) {
	var encrypted io.WriteCloser
	if recipient != nil {
		var err error
		encrypted, err = age.Encrypt(output, recipient)
		if err != nil {
			return dumpMetadata{}, err
		}
		output = encrypted
	}
	var compressed io.WriteCloser
	switch s.Compression {
	case "zstd":
		encoder, err := zstd.NewWriter(output, zstd.WithEncoderConcurrency(1))
		if err != nil {
			return dumpMetadata{}, err
		}
		compressed = encoder
	case "gzip":
		compressed = gzip.NewWriter(output)
	default:
		return dumpMetadata{}, errors.New("compression must be zstd or gzip")
	}
	counter := &countWriter{}
	metadata, err := dump(ctx, s, io.MultiWriter(compressed, counter))
	if err != nil {
		return metadata, err
	}
	if counter.size == 0 {
		return metadata, errors.New("database dump was empty")
	}
	if err := compressed.Close(); err != nil {
		return metadata, err
	}
	if encrypted != nil {
		err = encrypted.Close()
	}
	return metadata, err
}

func manifests(ctx context.Context, target Target, job string) ([]Manifest, error) {
	keys, err := target.List(ctx, job+"/")
	if err != nil {
		return nil, err
	}
	var list []Manifest
	for _, key := range keys {
		id := strings.TrimSuffix(strings.TrimPrefix(key, job+"/"), ".manifest.json")
		if !strings.HasSuffix(key, ".manifest.json") || !backupID.MatchString(id) {
			continue
		}
		m, err := readManifest(ctx, target, job, id)
		if err != nil {
			return nil, err
		}
		list = append(list, m)
	}
	slices.SortFunc(list, func(a, b Manifest) int {
		if same := b.Timestamp.Compare(a.Timestamp); same != 0 {
			return same
		}
		return strings.Compare(b.ID, a.ID)
	})
	return list, nil
}

func readManifest(ctx context.Context, target Target, job, id string) (Manifest, error) {
	m := Manifest{Job: job, ID: id}
	r, err := target.Open(ctx, m.marker())
	if err != nil {
		return m, err
	}
	defer r.Close()
	m = Manifest{}
	data, err := io.ReadAll(io.LimitReader(r, 32*1024+1))
	if err != nil {
		return m, err
	}
	if len(data) > 32*1024 || json.Unmarshal(data, &m) != nil {
		return m, fmt.Errorf("invalid backup manifest %s", id)
	}
	if _, err := hex.DecodeString(m.SHA256); err != nil || len(m.SHA256) != 64 || m.Size <= 0 ||
		m.Job != job || m.ID != id || m.Timestamp.IsZero() {
		return m, fmt.Errorf("invalid backup manifest %s", id)
	}
	return m, nil
}

func selectManifest(ctx context.Context, target Target, job, id string) (Manifest, error) {
	if id == "" || id == "latest" {
		list, err := manifests(ctx, target, job)
		if err != nil {
			return Manifest{}, err
		}
		if len(list) == 0 {
			return Manifest{}, errors.New("no backups found for this job")
		}
		return list[0], nil
	}
	if !backupID.MatchString(id) {
		return Manifest{}, errors.New("use latest or a backup ID from buckit list")
	}
	return readManifest(ctx, target, job, id)
}

func decode(ctx context.Context, target Target, m Manifest, s Settings, identity string, dst io.Writer) error {
	artifact, err := target.Open(ctx, m.key())
	if err != nil {
		return err
	}
	defer artifact.Close()
	hash, n := sha256.New(), &countWriter{}
	raw := io.TeeReader(artifact, io.MultiWriter(hash, n))
	var compressed io.Reader = raw
	if m.Encryption != "" {
		var identities []age.Identity
		switch m.Encryption {
		case "recipient":
			if identity == "" {
				return errors.New("supply --identity with the age private key file")
			}
			key, err := os.Open(identity)
			if err != nil {
				return err
			}
			identities, err = age.ParseIdentities(key)
			_ = key.Close()
			if err != nil {
				return err
			}
		case "passphrase":
			if s.Passphrase == "" {
				return errors.New("set BUCKIT_AGE_PASSPHRASE or the passphrase in secrets.yaml")
			}
			id, err := age.NewScryptIdentity(s.Passphrase)
			if err != nil {
				return err
			}
			identities = []age.Identity{id}
		default:
			return errors.New("unknown backup encryption")
		}
		compressed, err = age.Decrypt(raw, identities...)
		if err != nil {
			return fmt.Errorf("decrypt: %w", err)
		}
	}
	switch m.Compression {
	case "gzip":
		decoded, err := gzip.NewReader(compressed)
		if err != nil {
			return err
		}
		_, err = io.Copy(dst, decoded)
		if err := errors.Join(err, decoded.Close()); err != nil {
			return err
		}
	case "zstd":
		decoded, err := zstd.NewReader(compressed, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(128<<20))
		if err != nil {
			return err
		}
		defer decoded.Close()
		if _, err := io.Copy(dst, decoded); err != nil {
			return err
		}
	default:
		return errors.New("unknown backup compression")
	}
	if _, err := io.Copy(io.Discard, raw); err != nil {
		return err
	}
	if n.size != m.Size || hex.EncodeToString(hash.Sum(nil)) != m.SHA256 {
		return errors.New("backup SHA-256 or size does not match its manifest")
	}
	return nil
}

func restore(ctx context.Context, target Target, m Manifest, s Settings, identity, output, dbURL string) error {
	if output != "" && dbURL != "" {
		return errors.New("use --output or --to, not both")
	}
	dir := ""
	if output != "" {
		dir = filepath.Dir(output)
	}
	tmp, err := os.CreateTemp(dir, ".buckit-restore-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	if err := decode(ctx, target, m, s, identity, tmp); err != nil {
		return err
	}
	if output != "" {
		if err := tmp.Sync(); err != nil {
			return err
		}
		if err := tmp.Close(); err != nil {
			return err
		}
		return os.Link(tmp.Name(), output)
	}
	if dbURL == "" {
		return errors.New("specify --output for a dump file, or --to for an empty destination database")
	}
	if m.Engine == "sqlite" {
		path, err := sqlitePath(dbURL)
		if err != nil {
			return err
		}
		if _, err := tmp.Seek(0, io.SeekStart); err != nil {
			return err
		}
		return putLocal(ctx, path, tmp)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return err
	}
	s.DB, s.From, s.MongoURI, s.DBPassword = m.Engine, dbURL, "", os.Getenv("BUCKIT_RESTORE_PASSWORD")
	if err := s.separateSecrets(); err != nil {
		return err
	}
	var mongoArgs []string
	if m.Engine == "mongo" {
		var err error
		s.MongoURI, mongoArgs, err = mongoRestoreDestination(s.MongoURI, m.Database)
		if err != nil {
			return err
		}
	}
	cmd, cleanup, err := databaseCommand(ctx, s, true)
	if err != nil {
		return err
	}
	defer cleanup()
	cmd.Args = append(cmd.Args, mongoArgs...)
	cmd.Stdin = tmp
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("restore into destination failed: %w", err)
	}
	return nil
}
