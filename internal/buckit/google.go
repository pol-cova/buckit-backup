package buckit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

	"cloud.google.com/go/storage"
	"github.com/skip2/go-qrcode"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/drive/v3"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
)

type gcsTarget struct {
	client *storage.Client
	bucket *storage.BucketHandle
	prefix string
}

func newGCS(ctx context.Context, bucket, prefix string, s Settings) (Target, error) {
	opts := []option.ClientOption{storage.WithJSONReads()}
	if emulator := os.Getenv("STORAGE_EMULATOR_HOST"); emulator != "" {
		if _, err := secureEndpoint(emulator); err != nil {
			return nil, err
		}
	} else if s.GCSKey != "" || s.GCSFile != "" {
		key := []byte(s.GCSKey)
		if len(key) == 0 {
			var err error
			key, err = os.ReadFile(s.GCSFile)
			if err != nil {
				return nil, err
			}
		}
		var meta struct{ Type string }
		if json.Unmarshal(key, &meta) != nil || meta.Type != "service_account" {
			return nil, errors.New("provide a Google Cloud service-account JSON key or use Application Default Credentials")
		}
		opts = append(opts, option.WithCredentialsJSON(key))
	}
	client, err := storage.NewClient(ctx, opts...)
	if err != nil {
		return nil, err
	}
	return &gcsTarget{client: client, bucket: client.Bucket(bucket), prefix: prefix}, nil
}

func (g *gcsTarget) Put(ctx context.Context, key string, r io.Reader) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	w := g.bucket.Object(objectKey(g.prefix, key)).If(storage.Conditions{DoesNotExist: true}).NewWriter(ctx)
	w.ContentType = "application/octet-stream"
	if _, err := io.Copy(w, r); err != nil {
		cancel()
		_ = w.Close()
		return err
	}
	return w.Close()
}

func (g *gcsTarget) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	return g.bucket.Object(objectKey(g.prefix, key)).NewReader(ctx)
}
func (g *gcsTarget) Delete(ctx context.Context, key string) error {
	err := g.bucket.Object(objectKey(g.prefix, key)).Delete(ctx)
	if errors.Is(err, storage.ErrObjectNotExist) {
		return nil
	}
	return err
}
func (g *gcsTarget) List(ctx context.Context, prefix string) ([]string, error) {
	items := g.bucket.Objects(ctx, &storage.Query{Prefix: objectKey(g.prefix, prefix)})
	var out []string
	for {
		item, err := items.Next()
		if err == iterator.Done {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		name := item.Name
		if g.prefix != "" {
			name = strings.TrimPrefix(name, g.prefix+"/")
		}
		out = append(out, name)
	}
}
func (g *gcsTarget) Close() error { return g.client.Close() }

type driveTarget struct {
	files  *drive.FilesService
	folder string
}

var driveID = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

const driveFolderType = "application/vnd.google-apps.folder"

func driveConfig(s Settings) *oauth2.Config {
	if s.DriveID == "" && s.DriveSecret == "" {
		s.DriveID, s.DriveSecret = googleClientID, googleClientSecret
	}
	return &oauth2.Config{
		ClientID: s.DriveID, ClientSecret: s.DriveSecret, Endpoint: google.Endpoint,
		Scopes: []string{drive.DriveFileScope},
	}
}

func deviceLogin(ctx context.Context, s *Settings, out io.Writer) error {
	cfg := driveConfig(*s)
	if cfg.ClientID == "" || cfg.ClientSecret == "" {
		return errors.New("this build has no complete Google sign-in credentials; use a configured Buckit release or set BUCKIT_GOOGLE_CLIENT_ID and BUCKIT_GOOGLE_CLIENT_SECRET")
	}
	return authorizeDrive(ctx, s, out, cfg)
}

func authorizeDrive(ctx context.Context, s *Settings, out io.Writer, cfg *oauth2.Config) error {
	device, err := cfg.DeviceAuth(ctx)
	if err != nil {
		return errors.New("Google rejected the Drive device authorization request; check the client type and scope")
	}
	fmt.Fprintf(out, "Open %s and enter %s to link Google Drive.\n", device.VerificationURI, device.UserCode)
	if qr, err := qrcode.New(device.VerificationURI, qrcode.Medium); err == nil {
		fmt.Fprint(out, qr.ToSmallString(false))
	}
	token, err := cfg.DeviceAccessToken(ctx, device)
	if err != nil {
		return errors.New("Google Drive was not authorized before the device code expired")
	}
	if token.RefreshToken == "" {
		return errors.New("Google did not return a refresh token; revoke this app's access and try again")
	}
	s.DriveRefresh = token.RefreshToken
	return nil
}

func newDrive(ctx context.Context, folder string, s Settings) (Target, error) {
	cfg := driveConfig(s)
	if cfg.ClientID == "" || cfg.ClientSecret == "" || s.DriveRefresh == "" {
		return nil, errors.New("run buckit init to link Google Drive with device OAuth")
	}
	if folder != "" && !driveID.MatchString(folder) {
		return nil, errors.New("gdrive:// expects a folder ID, not a Drive URL")
	}
	source := cfg.TokenSource(ctx, &oauth2.Token{RefreshToken: s.DriveRefresh})
	api, err := drive.NewService(ctx, option.WithHTTPClient(oauth2.NewClient(ctx, source)))
	if err != nil {
		return nil, err
	}
	return openDriveFolder(ctx, api.Files, folder)
}

func openDriveFolder(ctx context.Context, files *drive.FilesService, folder string) (Target, error) {
	t := &driveTarget{files: files, folder: folder}
	if folder != "" {
		info, err := files.Get(folder).SupportsAllDrives(true).Fields("mimeType,trashed,capabilities(canAddChildren)").Context(ctx).Do()
		if err != nil {
			var apiErr *googleapi.Error
			if errors.As(err, &apiErr) && (apiErr.Code == 403 || apiErr.Code == 404) {
				return nil, errors.New("Buckit cannot access that Drive folder; choose it in the picker with the same Google account used for Buckit")
			}
			return nil, err
		}
		if info.MimeType != driveFolderType || info.Trashed || info.Capabilities == nil || !info.Capabilities.CanAddChildren {
			return nil, errors.New("choose a Drive folder where you can add files")
		}
	} else {
		page, err := files.List().
			Q("'root' in parents and trashed = false and mimeType = '" + driveFolderType + "' and appProperties has { key='buckit' and value='root' }").
			PageSize(2).Fields("files(id)").Context(ctx).Do()
		if err != nil {
			return nil, err
		}
		switch len(page.Files) {
		case 0:
			dir, err := files.Create(&drive.File{
				Name: "Buckit Backups", MimeType: driveFolderType,
				AppProperties: map[string]string{"buckit": "root"},
			}).Fields("id").Context(ctx).Do()
			if err != nil {
				return nil, err
			}
			t.folder = dir.Id
		case 1:
			t.folder = page.Files[0].Id
		default:
			return nil, errors.New("multiple Buckit folders found; select one with gdrive://folderID")
		}
	}
	return t, nil
}

func (t *driveTarget) query() string {
	return "'" + t.folder + "' in parents and trashed = false"
}

func (t *driveTarget) Put(ctx context.Context, key string, r io.Reader) error {
	_, err := t.files.Create(&drive.File{
		Name: strings.ReplaceAll(key, "/", "--"), Parents: []string{t.folder},
		AppProperties: map[string]string{"buckitKey": key},
	}).Media(r, googleapi.ContentType("application/octet-stream")).Fields("id").
		SupportsAllDrives(true).Context(ctx).Do()
	return err
}

func (t *driveTarget) List(ctx context.Context, prefix string) ([]string, error) {
	var names []string
	err := t.files.List().Q(t.query()).SupportsAllDrives(true).IncludeItemsFromAllDrives(true).
		Fields("nextPageToken,files(appProperties)").Pages(ctx, func(page *drive.FileList) error {
		for _, file := range page.Files {
			if key := file.AppProperties["buckitKey"]; strings.HasPrefix(key, prefix) {
				names = append(names, key)
			}
		}
		return nil
	})
	return names, err
}

func (t *driveTarget) find(ctx context.Context, key string) (string, error) {
	page, err := t.files.List().Q(t.query() + " and appProperties has { key='buckitKey' and value='" + key + "' }").
		SupportsAllDrives(true).IncludeItemsFromAllDrives(true).Fields("files(id)").PageSize(2).Context(ctx).Do()
	if err != nil {
		return "", err
	}
	switch len(page.Files) {
	case 0:
		return "", os.ErrNotExist
	case 1:
		return page.Files[0].Id, nil
	default:
		return "", errors.New("duplicate Buckit objects in Drive")
	}
}

func (t *driveTarget) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	id, err := t.find(ctx, key)
	if err != nil {
		return nil, err
	}
	result, err := t.files.Get(id).SupportsAllDrives(true).Context(ctx).Download()
	if err != nil {
		return nil, err
	}
	return result.Body, nil
}
func (t *driveTarget) Delete(ctx context.Context, key string) error {
	id, err := t.find(ctx, key)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = t.files.Update(id, &drive.File{Trashed: true}).Fields("id").SupportsAllDrives(true).Context(ctx).Do()
	return err
}
func (*driveTarget) Close() error { return nil }
