package buckit

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
	"modernc.org/sqlite"
)

type dumpMetadata struct {
	EngineVersion string
	ToolVersion   string
	Database      string
}

type headerBuffer struct{ bytes.Buffer }

func (b *headerBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if keep := min(n, 32768-b.Len()); keep > 0 {
		_, _ = b.Buffer.Write(p[:keep])
	}
	return n, nil
}

var engineLine = regexp.MustCompile(`(?m)^-- (?:Dumped from database version|Server version)[ \t]+([^\r\n]+)`)

func dump(ctx context.Context, s Settings, w io.Writer) (dumpMetadata, error) {
	if s.DB == "sqlite" {
		return sqliteDump(ctx, s.From, w)
	}
	if err := s.separateSecrets(); err != nil {
		return dumpMetadata{}, err
	}
	cmd, cleanup, err := databaseCommand(ctx, s, false)
	if err != nil {
		return dumpMetadata{}, err
	}
	defer cleanup()
	header := &headerBuffer{}
	cmd.Stdout = io.MultiWriter(w, header)
	if err := cmd.Run(); err != nil {
		return dumpMetadata{}, fmt.Errorf("%s failed: %w (check connection, TLS and permissions)", filepath.Base(cmd.Path), err)
	}
	meta := dumpMetadata{ToolVersion: toolVersion(ctx, cmd.Path)}
	if match := engineLine.FindStringSubmatch(header.String()); len(match) > 0 {
		meta.EngineVersion = strings.TrimSpace(match[1])
	}
	if u, err := url.Parse(s.From); err == nil {
		meta.Database = strings.TrimPrefix(u.Path, "/")
	}
	if meta.Database == "" {
		meta.Database = os.Getenv("PGDATABASE")
	}
	if s.DB == "mongo" {
		if u, err := url.Parse(s.MongoURI); err == nil {
			meta.Database = strings.TrimPrefix(u.Path, "/")
		}
		meta.EngineVersion = mongoArchiveField(header.Bytes(), "server_version")
		if toolVersion := mongoArchiveField(header.Bytes(), "tool_version"); toolVersion != "" {
			meta.ToolVersion = toolVersion
		}
	}
	return meta, nil
}

func mongoArchiveField(data []byte, name string) string {
	const magic = 0x8199e26d
	if len(data) < 9 || binary.LittleEndian.Uint32(data) != magic {
		return ""
	}
	n := int(binary.LittleEndian.Uint32(data[4:]))
	if n < 5 || n > len(data)-4 {
		return ""
	}
	// A BSON string element starts with type 0x02, followed by the field name.
	_, value, ok := bytes.Cut(data[8:4+n], []byte("\x02"+name+"\x00"))
	if !ok || len(value) < 5 {
		return ""
	}
	size := int(binary.LittleEndian.Uint32(value))
	if size < 2 || size > len(value)-4 || value[size+3] != 0 {
		return ""
	}
	return string(value[4 : size+3])
}

func toolVersion(ctx context.Context, name string) string {
	data, _ := exec.CommandContext(ctx, name, "--version").Output()
	line, _, _ := strings.Cut(string(data), "\n")
	return strings.TrimSpace(line)
}

func sqlitePath(source string) (string, error) {
	if source == "" {
		return "", errors.New("supply the SQLite file with --from")
	}
	if strings.HasPrefix(source, "file:") {
		u, err := url.Parse(source)
		if err != nil || (u.Host != "" && u.Host != "localhost") || u.Opaque != "" {
			return "", errors.New("use a local SQLite path or a file:/// URL")
		}
		source = filepath.FromSlash(u.Path)
		if len(source) > 2 && source[0] == filepath.Separator && source[2] == ':' {
			source = source[1:]
		}
	}
	return filepath.Abs(source)
}

func sqliteDump(ctx context.Context, source string, w io.Writer) (dumpMetadata, error) {
	path, err := sqlitePath(source)
	if err != nil {
		return dumpMetadata{}, err
	}
	uri := (&url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: "mode=ro&_pragma=busy_timeout(5000)"}).String()
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return dumpMetadata{}, err
	}
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return dumpMetadata{}, err
	}
	defer conn.Close()
	var version string
	if err := conn.QueryRowContext(ctx, "SELECT sqlite_version()").Scan(&version); err != nil {
		return dumpMetadata{}, err
	}
	memory := "file:buckit-" + newID() + "?mode=memory&cache=shared"
	dst, err := sql.Open("sqlite", memory)
	if err != nil {
		return dumpMetadata{}, err
	}
	defer dst.Close()
	target, err := dst.Conn(ctx)
	if err != nil {
		return dumpMetadata{}, err
	}
	defer target.Close()
	err = conn.Raw(func(driver any) error {
		backup, err := driver.(interface {
			NewBackup(string) (*sqlite.Backup, error)
		}).NewBackup(memory)
		if err != nil {
			return err
		}
		for {
			if err := ctx.Err(); err != nil {
				return errors.Join(err, backup.Finish())
			}
			more, err := backup.Step(512)
			if !more || err != nil {
				return errors.Join(err, backup.Finish())
			}
		}
	})
	if err != nil {
		return dumpMetadata{}, err
	}
	err = target.Raw(func(driver any) error {
		data, err := driver.(interface{ Serialize() ([]byte, error) }).Serialize()
		if err != nil {
			return err
		}
		_, err = io.Copy(w, bytes.NewReader(data))
		return err
	})
	return dumpMetadata{EngineVersion: version, ToolVersion: "embedded SQLite " + version, Database: filepath.Base(path)}, err
}

func findTool(names []string, hint string) (string, error) {
	for _, name := range names {
		if path, err := exec.LookPath(name); err == nil {
			return path, nil
		}
	}
	return "", fmt.Errorf("missing %s; install %s and add it to PATH", strings.Join(names, " or "), hint)
}

func mongoRestoreDestination(uri, source string) (string, []string, error) {
	target, err := url.Parse(uri)
	if err != nil || (target.Scheme != "mongodb" && target.Scheme != "mongodb+srv") {
		return "", nil, errors.New("supply a valid MongoDB destination URI")
	}
	db := strings.TrimPrefix(target.Path, "/")
	if db == "" {
		return "", nil, errors.New("include an empty destination database in the MongoDB restore URI")
	}
	if source == "" || strings.ContainsAny(source+db, ".*$\\/") {
		return "", nil, errors.New("MongoDB database restore needs a backup of one named source database")
	}
	query := target.Query()
	if target.User != nil && !query.Has("authSource") {
		query.Set("authSource", db)
	}
	target.Path, target.RawPath, target.RawQuery = "", "", query.Encode()
	return target.String(), []string{"--nsInclude", source + ".*", "--nsFrom", source + ".*", "--nsTo", db + ".*"}, nil
}

func databaseCommand(ctx context.Context, s Settings, restore bool) (*exec.Cmd, func(), error) {
	noCleanup := func() {}
	var path string
	var err error
	switch s.DB {
	case "postgres":
		name := "pg_dump"
		if restore {
			name = "psql"
		}
		path, err = findTool([]string{name}, "the PostgreSQL client tools (match your server major version)")
		if err != nil {
			return nil, noCleanup, err
		}
		args := []string{"--no-password"}
		if restore {
			args = append(args, "--no-psqlrc", "--set=ON_ERROR_STOP=1", "--single-transaction", "--file=-")
		} else {
			args = append(args, "--no-owner", "--no-privileges")
		}
		if s.From != "" {
			u, err := url.Parse(s.From)
			if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
				return nil, noCleanup, errors.New("PostgreSQL needs a postgres:// or postgresql:// URL")
			}
			args = append(args, "--dbname="+s.From)
		} else if os.Getenv("PGDATABASE") == "" && os.Getenv("PGSERVICE") == "" {
			return nil, noCleanup, errors.New("set --from to a PostgreSQL URL, PGDATABASE or PGSERVICE")
		}
		cmd := exec.CommandContext(ctx, path, args...)
		cmd.Env = os.Environ()
		if s.DBPassword != "" {
			cmd.Env = append(cmd.Env, "PGPASSWORD="+s.DBPassword)
		}
		if os.Getenv("PGSSLMODE") == "" {
			cmd.Env = append(cmd.Env, "PGSSLMODE=verify-full")
		}
		if os.Getenv("PGCONNECT_TIMEOUT") == "" {
			cmd.Env = append(cmd.Env, "PGCONNECT_TIMEOUT=15")
		}
		return cmd, noCleanup, nil
	case "mysql", "mariadb":
		names := []string{"mysqldump", "mariadb-dump"}
		if s.DB == "mariadb" {
			names[0], names[1] = names[1], names[0]
		}
		if restore {
			names = []string{"mariadb", "mysql"}
		}
		path, err = findTool(names, "the MySQL or MariaDB client tools")
		if err != nil {
			return nil, noCleanup, err
		}
		u, err := url.Parse(s.From)
		if err != nil || (u.Scheme != "mysql" && u.Scheme != "mariadb") || strings.TrimPrefix(u.Path, "/") == "" {
			return nil, noCleanup, errors.New("MySQL/MariaDB needs a mysql://user@host/database URL")
		}
		args := []string{"--no-defaults"}
		if !restore {
			args = append(args, "--single-transaction", "--quick", "--skip-lock-tables", "--no-tablespaces", "--routines", "--events")
		}
		if u.Hostname() != "" {
			args = append(args, "--host="+u.Hostname())
		}
		if u.Port() != "" {
			args = append(args, "--port="+u.Port())
		}
		if u.User != nil {
			args = append(args, "--user="+u.User.Username())
		}
		maria := strings.Contains(strings.ToLower(filepath.Base(path)), "mariadb") ||
			strings.Contains(strings.ToLower(toolVersion(ctx, path)), "mariadb")
		if u.Query().Get("tls") == "disable" {
			if maria {
				args = append(args, "--skip-ssl")
			} else {
				args = append(args, "--ssl-mode=DISABLED")
			}
		} else if maria {
			args = append(args, "--ssl", "--ssl-verify-server-cert")
		} else {
			args = append(args, "--ssl-mode=VERIFY_IDENTITY")
		}
		if ca := u.Query().Get("ssl-ca"); ca != "" {
			args = append(args, "--ssl-ca="+ca)
		}
		args = append(args, "--", strings.TrimPrefix(u.Path, "/"))
		cmd := exec.CommandContext(ctx, path, args...)
		cmd.Env = os.Environ()
		if s.DBPassword != "" {
			cmd.Env = append(cmd.Env, "MYSQL_PWD="+s.DBPassword)
		}
		return cmd, noCleanup, nil
	case "mongo":
		name := "mongodump"
		if restore {
			name = "mongorestore"
		}
		path, err = findTool([]string{name}, "MongoDB Database Tools")
		if err != nil {
			return nil, noCleanup, err
		}
		if !strings.HasPrefix(s.MongoURI, "mongodb://") && !strings.HasPrefix(s.MongoURI, "mongodb+srv://") {
			return nil, noCleanup, errors.New("supply a MongoDB connection URI")
		}
		dir, err := os.MkdirTemp("", "buckit-mongo-")
		if err != nil {
			return nil, noCleanup, err
		}
		cleanup := func() { _ = os.RemoveAll(dir) }
		config := filepath.Join(dir, "options.yaml")
		data, err := yaml.Marshal(map[string]string{"uri": s.MongoURI})
		if err != nil {
			cleanup()
			return nil, noCleanup, err
		}
		if err := os.WriteFile(config, data, 0o600); err != nil {
			cleanup()
			return nil, noCleanup, err
		}
		return exec.CommandContext(ctx, path, "--archive", "--config="+config), cleanup, nil
	default:
		return nil, noCleanup, errors.New("choose postgres, mysql, mariadb, mongo or sqlite with --db")
	}
}
