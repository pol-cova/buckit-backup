package buckit

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Job         string `yaml:"job"`
	DB          string `yaml:"db"`
	From        string `yaml:"from"`
	To          string `yaml:"to"`
	Compression string `yaml:"compression"`
	Recipient   string `yaml:"age_recipient,omitempty"`
	Encryption  string `yaml:"encryption,omitempty"`
	Schedule    string `yaml:"schedule,omitempty"`
	Retention   Policy `yaml:"retention"`
	Endpoint    string `yaml:"s3_endpoint,omitempty"`
	Region      string `yaml:"s3_region,omitempty"`
	R2Account   string `yaml:"r2_account_id,omitempty"`
}

type Secrets struct {
	DBPassword   string `yaml:"db_password,omitempty"`
	MongoURI     string `yaml:"mongo_uri,omitempty"`
	Passphrase   string `yaml:"age_passphrase,omitempty"`
	DriveID      string `yaml:"drive_client_id,omitempty"`
	DriveSecret  string `yaml:"drive_client_secret,omitempty"`
	DriveRefresh string `yaml:"drive_refresh_token,omitempty"`
	GCSFile      string `yaml:"gcs_service_account_file,omitempty"`
	GCSKey       string `yaml:"gcs_service_account_json,omitempty"`
	S3Key        string `yaml:"s3_access_key,omitempty"`
	S3Secret     string `yaml:"s3_secret_key,omitempty"`
	S3Session    string `yaml:"s3_session_token,omitempty"`
	SSHKey       string `yaml:"ssh_identity_file,omitempty"`
	SSHPrivate   string `yaml:"ssh_private_key,omitempty"`
	KnownHosts   string `yaml:"ssh_known_hosts,omitempty"`
	Webhook      string `yaml:"failure_webhook,omitempty"`
}

type Settings struct {
	Config
	Secrets
	path string
}

type Overrides struct {
	config, db, from, to, job          string
	googleClientID, googleClientSecret string
	initDefaults                       bool
}

var jobPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)

func configPath(explicit string) (string, error) {
	if explicit == "" {
		explicit = os.Getenv("BUCKIT_CONFIG")
	}
	if explicit != "" {
		return filepath.Abs(explicit)
	}
	if runtime.GOOS != "windows" && os.Geteuid() == 0 {
		return "/etc/buckit/config.yaml", nil
	}
	dir, err := os.UserConfigDir()
	return filepath.Join(dir, "buckit", "config.yaml"), err
}

func companion(path, name string) string {
	if filepath.Base(path) == "config.yaml" {
		return filepath.Join(filepath.Dir(path), name)
	}
	return path + "." + name
}

func load(o Overrides) (Settings, error) {
	path, err := configPath(o.config)
	if err != nil {
		return Settings{}, err
	}
	s := Settings{Config: Config{Job: "default", Compression: "zstd"}, path: path}
	if o.initDefaults {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			s.Schedule = "0 3 * * *"
			s.Retention = Policy{Daily: 7, Weekly: 4, Monthly: 6}
		}
	}
	if err := readYAML(path, &s.Config); err != nil {
		return s, err
	}
	secretsPath := companion(path, "secrets.yaml")
	if info, err := os.Stat(secretsPath); err == nil && runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return s, fmt.Errorf("make %s private (chmod 600)", secretsPath)
	}
	if err := readYAML(secretsPath, &s.Secrets); err != nil {
		return s, err
	}
	for _, pair := range []struct {
		key string
		ptr *string
	}{
		{"BUCKIT_JOB", &s.Job}, {"BUCKIT_DB", &s.DB}, {"BUCKIT_FROM", &s.From}, {"BUCKIT_TO", &s.To},
		{"BUCKIT_COMPRESSION", &s.Compression}, {"BUCKIT_AGE_RECIPIENT", &s.Recipient},
		{"BUCKIT_ENCRYPTION", &s.Encryption}, {"BUCKIT_SCHEDULE", &s.Schedule},
		{"BUCKIT_S3_ENDPOINT", &s.Endpoint}, {"BUCKIT_S3_REGION", &s.Region}, {"BUCKIT_R2_ACCOUNT_ID", &s.R2Account},
		{"BUCKIT_DB_PASSWORD", &s.DBPassword}, {"BUCKIT_MONGO_URI", &s.MongoURI},
		{"BUCKIT_AGE_PASSPHRASE", &s.Passphrase}, {"BUCKIT_DRIVE_CLIENT_ID", &s.DriveID},
		{"BUCKIT_DRIVE_CLIENT_SECRET", &s.DriveSecret}, {"BUCKIT_DRIVE_REFRESH_TOKEN", &s.DriveRefresh},
		{"BUCKIT_GOOGLE_CLIENT_ID", &s.DriveID}, {"BUCKIT_GOOGLE_CLIENT_SECRET", &s.DriveSecret},
		{"BUCKIT_S3_ACCESS_KEY", &s.S3Key}, {"BUCKIT_S3_SECRET_KEY", &s.S3Secret}, {"BUCKIT_S3_SESSION_TOKEN", &s.S3Session},
		{"BUCKIT_GCS_KEY", &s.GCSFile}, {"BUCKIT_SSH_KEY", &s.SSHKey},
		{"BUCKIT_SSH_KNOWN_HOSTS", &s.KnownHosts}, {"BUCKIT_FAILURE_WEBHOOK", &s.Webhook},
	} {
		if value, ok := os.LookupEnv(pair.key); ok {
			*pair.ptr = value
		}
	}
	for key, field := range map[string]*int{
		"BUCKIT_KEEP_LAST": &s.Retention.Last, "BUCKIT_KEEP_DAILY": &s.Retention.Daily,
		"BUCKIT_KEEP_WEEKLY": &s.Retention.Weekly, "BUCKIT_KEEP_MONTHLY": &s.Retention.Monthly,
		"BUCKIT_MAX_AGE_DAYS": &s.Retention.MaxAgeDays,
	} {
		if value, ok := os.LookupEnv(key); ok {
			n, err := strconv.Atoi(value)
			if err != nil {
				return s, fmt.Errorf("%s must be a whole number", key)
			}
			*field = n
		}
	}
	if o.job != "" {
		s.Job = o.job
	}
	if o.db != "" {
		s.DB = o.db
	}
	if o.from != "" {
		s.From = o.from
		if strings.HasPrefix(o.from, "mongodb") {
			s.MongoURI = ""
		}
	}
	if o.to != "" {
		s.To = o.to
	}
	if o.googleClientID != "" {
		s.DriveID = o.googleClientID
	}
	if o.googleClientSecret != "" {
		s.DriveSecret = o.googleClientSecret
	}
	if s.DB == "" {
		if scheme, _, ok := strings.Cut(s.From, ":"); ok {
			switch scheme {
			case "postgres", "postgresql":
				s.DB = "postgres"
			case "mysql", "mariadb":
				s.DB = scheme
			case "mongodb", "mongodb+srv":
				s.DB = "mongo"
			case "file":
				s.DB = "sqlite"
			}
		}
	}
	if !jobPattern.MatchString(s.Job) {
		return s, errors.New("job must be 1–40 lowercase letters, digits or hyphens and start alphanumeric")
	}
	return s, nil
}

func (s *Settings) separateSecrets() error {
	if s.DB == "mongo" {
		if s.From != "" {
			s.MongoURI = s.From
			s.From = ""
		}
		return nil
	}
	if s.From == "" || s.DB == "sqlite" {
		return nil
	}
	u, err := url.Parse(s.From)
	if err != nil || u.Scheme == "" || u.Opaque != "" {
		return errors.New("invalid database connection URL")
	}
	if u.User != nil {
		if pass, has := u.User.Password(); has {
			s.DBPassword = pass
		}
		u.User = url.User(u.User.Username())
	}
	query := u.Query()
	if query.Has("password") {
		s.DBPassword = query.Get("password")
		query.Del("password")
	}
	u.RawQuery = query.Encode()
	s.From = u.String()
	return nil
}

func readYAML(path string, value any) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := yaml.Unmarshal(data, value); err != nil {
		return fmt.Errorf("invalid YAML in %s", path)
	}
	return nil
}

func writeYAML(path string, value any) error {
	data, err := yaml.Marshal(value)
	if err != nil {
		return err
	}
	return writePrivate(path, data)
}

func writePrivate(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".buckit-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, writeErr := tmp.Write(data)
	closeErr := tmp.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
