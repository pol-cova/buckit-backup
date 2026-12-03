package buckit

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/johannesboyne/gofakes3"
	"github.com/johannesboyne/gofakes3/backend/s3mem"
)

func demoDB(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "demo with spaces.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec("PRAGMA journal_mode=WAL; CREATE TABLE demo(message TEXT); INSERT INTO demo VALUES ('backup data');"); err != nil {
		t.Fatal(err)
	}
	return path
}

func fileURL(path string) string {
	return (&url.URL{Scheme: "file", Path: filepath.ToSlash(path)}).String()
}

func runCLI(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	cmd := Command("test")
	cmd.SetArgs(args)
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	returnOut := func(err error) (string, error) { return out.String(), err }
	return returnOut(cmd.ExecuteContext(t.Context()))
}

func TestSQLiteLiveWALAndEncryptedVerifyRestore(t *testing.T) {
	source := demoDB(t)
	storage := fileURL(t.TempDir())
	config := filepath.Join(t.TempDir(), "config.yaml")
	key, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(t.TempDir(), "identity")
	if err := os.WriteFile(keyFile, []byte(key.String()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BUCKIT_AGE_RECIPIENT", key.Recipient().String())
	args := []string{"--config", config, "--db", "sqlite", "--from", source}
	if out, err := runCLI(t, append(args, "init", "--non-interactive", "--to", storage)...); err != nil {
		t.Fatalf("init: %v (%s)", err, out)
	}
	if info, err := os.Stat(companion(config, "secrets.yaml")); err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o600) {
		t.Fatalf("expected private secrets file, got %v %v", info, err)
	}
	if out, err := runCLI(t, "--config", config, "verify", "--identity", keyFile); err != nil || !strings.Contains(out, "SHA-256 matches") {
		t.Fatalf("verify: %v (%s)", err, out)
	}
	output := filepath.Join(t.TempDir(), "restored.sqlite")
	restoreArgs := []string{"--config", config, "restore", "latest", "--identity", keyFile, "--to", output}
	if out, err := runCLI(t, restoreArgs...); err != nil {
		t.Fatalf("restore: %v (%s)", err, out)
	}
	if _, err := runCLI(t, restoreArgs...); err == nil {
		t.Fatal("restore overwrote an existing file")
	}
	db, err := sql.Open("sqlite", output)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var result string
	if err := db.QueryRow("SELECT message FROM demo").Scan(&result); err != nil || result != "backup data" {
		t.Fatalf("restored row = %q, %v", result, err)
	}
}

func TestS3CompatibleBackupVerifyAndPrune(t *testing.T) {
	backend := s3mem.New()
	if err := backend.CreateBucket("proof-bucket"); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(gofakes3.New(backend).Server())
	defer server.Close()
	t.Setenv("BUCKIT_S3_ENDPOINT", server.URL)
	t.Setenv("BUCKIT_S3_REGION", "us-east-1")
	t.Setenv("AWS_ACCESS_KEY_ID", "example-access")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "example-secret")
	config := filepath.Join(t.TempDir(), "config.yaml")
	storage := "s3://proof-bucket/dumps"
	source := demoDB(t)
	for range 2 {
		if out, err := runCLI(t, "--config", config, "backup", "--db", "sqlite", "--from", source, "--to", storage); err != nil {
			t.Fatalf("backup to S3: %v (%s)", err, out)
		}
	}
	t.Setenv("BUCKIT_KEEP_LAST", "1")
	if out, err := runCLI(t, "--config", config, "prune", "--to", storage, "--dry-run"); err != nil || !strings.Contains(out, "Would expire") {
		t.Fatalf("preview: %v (%s)", err, out)
	}
	if out, err := runCLI(t, "--config", config, "list", "--to", storage); err != nil || strings.Count(out, "\n") != 2 {
		t.Fatalf("dry-run changed target: %v (%s)", err, out)
	}
	if out, err := runCLI(t, "--config", config, "prune", "--to", storage); err != nil || !strings.Contains(out, "Expired") {
		t.Fatalf("prune: %v (%s)", err, out)
	}
	if out, err := runCLI(t, "--config", config, "verify", "--to", storage); err != nil || !strings.Contains(out, "SHA-256 matches") {
		t.Fatalf("verify after prune: %v (%s)", err, out)
	}
}

func TestGCSReadsNestedKeysViaJSONAPI(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || !strings.HasSuffix(r.URL.Path, "/b/bucket/o/path/job/object") || r.URL.Query().Get("alt") != "media" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		fmt.Fprint(w, "artifact")
	}))
	defer server.Close()
	t.Setenv("STORAGE_EMULATOR_HOST", server.URL)
	target, err := newGCS(t.Context(), "bucket", "path", Settings{})
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	r, err := target.Open(t.Context(), "job/object")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	data, err := io.ReadAll(r)
	if err != nil || string(data) != "artifact" {
		t.Fatalf("read GCS object: %q, %v", data, err)
	}
}

func TestNewestIntactBackupIsProtectedAndCorruptRestoreFails(t *testing.T) {
	ctx := t.Context()
	target := &localTarget{t.TempDir()}
	s := Settings{Config: Config{Job: "keep", DB: "sqlite", From: demoDB(t), Compression: "gzip", Retention: Policy{Last: 1}}}
	one, err := createBackup(ctx, s, target, "test")
	if err != nil {
		t.Fatal(err)
	}
	two, err := createBackup(ctx, s, target, "test")
	if err != nil {
		t.Fatal(err)
	}
	var invalid bytes.Buffer
	z := gzip.NewWriter(&invalid)
	_, _ = io.WriteString(z, "a complete but wrong dump")
	_ = z.Close()
	if err := os.WriteFile(target.path(two.key()), invalid.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := prune(ctx, target, s, false, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := decode(ctx, target, one, s, "", io.Discard); err != nil {
		t.Fatalf("last intact backup was not preserved: %v", err)
	}
	fresh := filepath.Join(t.TempDir(), "should-not-exist.sqlite")
	if err := restore(ctx, target, two, s, "", fresh, ""); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("expected SHA-256 rejection, got %v", err)
	}
	if _, err := os.Stat(fresh); !os.IsNotExist(err) {
		t.Fatal("invalid backup was published")
	}
}

func TestRetentionAndCron(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	var list []Manifest
	for i, offset := range []time.Duration{0, time.Hour, 25 * time.Hour, 26 * time.Hour, 8 * 24 * time.Hour, 40 * 24 * time.Hour} {
		list = append(list, Manifest{ID: fmt.Sprint(i), Timestamp: now.Add(-offset)})
	}
	expired := (Policy{Last: 2, Daily: 2, Weekly: 3, Monthly: 2, MaxAgeDays: 30}).expired(list, now)
	if len(expired) != 2 || expired[0].ID != "3" || expired[1].ID != "5" {
		t.Fatalf("unexpected expiration: %v", expired)
	}
	schedule, err := cronExpression("0 2 * * *")
	if err != nil || !schedule.Next(now).Equal(time.Date(2026, 6, 16, 2, 0, 0, 0, time.UTC)) {
		t.Fatalf("next cron run was wrong: %v", err)
	}
	if _, err := cronExpression("* * * * *\n#"); err == nil {
		t.Fatal("multiline cron accepted")
	}
}

func TestSeparatingCredentialsAndMissingTool(t *testing.T) {
	s := Settings{Config: Config{DB: "postgres", From: "postgres://writer:private@127.0.0.1/production?sslmode=verify-full"}}
	if err := s.separateSecrets(); err != nil || s.DBPassword != "private" || strings.Contains(s.From, "private") {
		t.Fatalf("credentials not separated: %v", err)
	}
	t.Setenv("PATH", "")
	if _, _, err := databaseCommand(context.Background(), s, false); err == nil || !strings.Contains(err.Error(), "install the PostgreSQL client tools") {
		t.Fatalf("missing client error: %v", err)
	}
}

func TestMongoRestoreMapsToNamedDatabase(t *testing.T) {
	uri, args, err := mongoRestoreDestination("mongodb://user@example.com/scratch", "original")
	if err != nil || uri != "mongodb://user@example.com?authSource=scratch" ||
		strings.Join(args, " ") != "--nsInclude original.* --nsFrom original.* --nsTo scratch.*" {
		t.Fatalf("unexpected MongoDB restore mapping: %s, %v, %v", uri, args, err)
	}
	if _, _, err := mongoRestoreDestination("mongodb://example.com", "original"); err == nil {
		t.Fatal("restore must not use the archive's original namespace implicitly")
	}
}

func TestMongoArchiveVersionMetadata(t *testing.T) {
	header := binary.LittleEndian.AppendUint32(nil, 0x8199e26d)
	header = binary.LittleEndian.AppendUint32(header, 30)
	header = append(header, "\x02server_version\x00"...)
	header = binary.LittleEndian.AppendUint32(header, 5)
	header = append(header, "8.0x\x00\x00"...)
	if got := mongoArchiveField(header, "server_version"); got != "8.0x" {
		t.Fatalf("unexpected server version: %q", got)
	}
	if got := mongoArchiveField(header[:11], "server_version"); got != "" {
		t.Fatalf("truncated header returned %q", got)
	}
}

func TestMariaDBCompatibilityExecutableUsesMariaTLSFlags(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX executable")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "mysqldump"), []byte("#!/bin/sh\necho 'mysqldump from 11.8.9-MariaDB'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	settings := Settings{Config: Config{DB: "mysql", From: "mysql://backup@db.example/wordpress"}}
	cmd, cleanup, err := databaseCommand(t.Context(), settings, false)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	args := strings.Join(cmd.Args, " ")
	if strings.Contains(args, "--ssl-mode") || !strings.Contains(args, "--ssl-verify-server-cert") {
		t.Fatalf("incorrect MariaDB TLS flags: %s", args)
	}
}
