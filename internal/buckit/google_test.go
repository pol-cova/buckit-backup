package buckit

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"golang.org/x/oauth2"
	"google.golang.org/api/drive/v3"
)

type driveMockTransport struct {
	base *url.URL
}

func (m driveMockTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.URL.Scheme, r.URL.Host = m.base.Scheme, m.base.Host
	return http.DefaultTransport.RoundTrip(r)
}

func driveMockContext(t *testing.T, handler http.HandlerFunc) context.Context {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	base, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	return context.WithValue(t.Context(), oauth2.HTTPClient, &http.Client{Transport: driveMockTransport{base}})
}

func TestDriveWizardAndPickedFolder(t *testing.T) {
	var polls, refreshes atomic.Int32
	ctx := driveMockContext(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/device/code" {
			if r.FormValue("client_id") != "mock-client" || r.FormValue("scope") != drive.DriveFileScope {
				t.Errorf("unexpected device authorization form: %v", r.PostForm)
			}
			io.WriteString(w, `{"device_code":"mock-device","user_code":"BUCK-TEST","verification_url":"https://www.google.com/device","expires_in":60,"interval":1}`)
			return
		}
		if r.URL.Path == "/token" {
			if r.FormValue("client_id") != "mock-client" {
				t.Error("unexpected token client")
			}
			switch r.FormValue("grant_type") {
			case "urn:ietf:params:oauth:grant-type:device_code":
				if r.FormValue("device_code") != "mock-device" {
					t.Error("wrong device code")
				}
				if polls.Add(1) == 1 {
					w.WriteHeader(http.StatusBadRequest)
					io.WriteString(w, `{"error":"authorization_pending"}`)
					return
				}
				io.WriteString(w, `{"access_token":"mock-login","token_type":"Bearer","expires_in":3600,"refresh_token":"mock-refresh"}`)
			case "refresh_token":
				if r.FormValue("refresh_token") != "mock-refresh" {
					t.Error("wrong refresh token")
				}
				refreshes.Add(1)
				io.WriteString(w, `{"access_token":"mock-access","token_type":"Bearer","expires_in":3600}`)
			default:
				t.Error("unexpected token grant")
				w.WriteHeader(http.StatusBadRequest)
			}
			return
		}
		if r.Header.Get("Authorization") != "Bearer mock-access" {
			t.Error("Drive request did not use refreshed access token")
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /drive/v3/files/selected":
			io.WriteString(w, `{"mimeType":"application/vnd.google-apps.folder","capabilities":{"canAddChildren":true}}`)
		case "GET /drive/v3/files/unselected":
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"error":{"code":404,"message":"not found"}}`)
		case "POST /upload/drive/v3/files":
			body, err := io.ReadAll(r.Body)
			if err != nil || !bytes.Contains(body, []byte(`"parents":["selected"]`)) ||
				!bytes.Contains(body, []byte(`"buckitKey":"demo/backup"`)) ||
				!bytes.Contains(body, []byte("snapshot contents")) {
				t.Error("upload did not contain the selected parent, object key and backup contents")
			}
			io.WriteString(w, `{"id":"uploaded"}`)
		case "GET /drive/v3/files":
			query := r.URL.Query().Get("q")
			if !strings.Contains(query, "'selected' in parents") {
				t.Errorf("list is not scoped to selected folder: %s", query)
			}
			io.WriteString(w, `{"files":[{"id":"uploaded","appProperties":{"buckitKey":"demo/backup"}}]}`)
		case "GET /drive/v3/files/uploaded":
			if r.URL.Query().Get("alt") != "media" {
				t.Error("expected download request")
			}
			io.WriteString(w, "snapshot contents")
		case "PATCH /drive/v3/files/uploaded":
			var file drive.File
			if err := json.NewDecoder(r.Body).Decode(&file); err != nil || !file.Trashed {
				t.Error("delete did not trash only the uploaded file")
			}
			io.WriteString(w, `{"id":"uploaded"}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	t.Setenv("BUCKIT_GOOGLE_CLIENT_ID", "mock-client")
	t.Setenv("BUCKIT_GOOGLE_CLIENT_SECRET", "mock-secret")
	t.Setenv("BUCKIT_DRIVE_REFRESH_TOKEN", "")
	path := filepath.Join(t.TempDir(), "config.yaml")
	cmd := Command("test")
	var terminal bytes.Buffer
	cmd.SetOut(&terminal)
	cmd.SetArgs([]string{"--config", path, "init", "--no-trial", "--reauthorize-drive"})
	cmd.SetIn(strings.NewReader("sqlite\n/srv/example.sqlite\nGoogle Drive\n2\nselected\n\n\n\n"))
	if err := cmd.ExecuteContext(ctx); err != nil {
		t.Fatalf("init: %v\n%s", err, &terminal)
	}
	t.Logf("Mock Google sign-in and folder choice:\n%s", &terminal)
	for _, prompt := range []string{"2) Choose an existing folder", googlePickerURL, "Paste the folder ID", "BUCK-TEST", "▄", "0 3 * * *"} {
		if !strings.Contains(terminal.String(), prompt) {
			t.Errorf("missing terminal output %q", prompt)
		}
	}
	if strings.Contains(terminal.String(), "mock-refresh") || strings.Contains(terminal.String(), "mock-secret") {
		t.Error("credentials appeared in terminal output")
	}
	secretsPath := companion(path, "secrets.yaml")
	var secrets Secrets
	if err := readYAML(secretsPath, &secrets); err != nil || secrets.DriveRefresh != "mock-refresh" {
		t.Fatal("refresh token was not saved")
	}
	if info, err := os.Stat(secretsPath); err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o600) {
		t.Fatalf("expected a private secrets file: %v", err)
	}
	var config Config
	if err := readYAML(path, &config); err != nil || config.To != "gdrive://selected" ||
		config.Schedule != "0 3 * * *" || config.Retention != (Policy{Daily: 7, Weekly: 4, Monthly: 6}) {
		t.Fatalf("unexpected saved configuration: %+v, %v", config, err)
	}
	s := Settings{Config: config, Secrets: secrets}
	target, err := openTarget(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	if err := target.Put(ctx, "demo/backup", strings.NewReader("snapshot contents")); err != nil {
		t.Fatal(err)
	}
	names, err := target.List(ctx, "demo/")
	if err != nil || len(names) != 1 || names[0] != "demo/backup" {
		t.Fatalf("list: %v, %v", names, err)
	}
	r, err := target.Open(ctx, "demo/backup")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(r)
	r.Close()
	if err != nil || string(body) != "snapshot contents" {
		t.Fatalf("download: %q, %v", body, err)
	}
	if err := target.Delete(ctx, "demo/backup"); err != nil {
		t.Fatal(err)
	}
	s.To = "gdrive://unselected"
	if _, err := openTarget(ctx, s); err == nil || !strings.Contains(err.Error(), "same Google account") {
		t.Fatalf("inaccessible folder: %v", err)
	}
	if polls.Load() != 2 || refreshes.Load() != 2 {
		t.Fatalf("unexpected device polls (%d) or refreshes (%d)", polls.Load(), refreshes.Load())
	}
}

func TestDriveDefaultFolderCreateAndReuse(t *testing.T) {
	var created atomic.Bool
	ctx := driveMockContext(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "POST /token":
			io.WriteString(w, `{"access_token":"mock-access","token_type":"Bearer","expires_in":3600}`)
		case "GET /drive/v3/files":
			if query := r.URL.Query().Get("q"); !strings.Contains(query, "'root' in parents") ||
				!strings.Contains(query, "key='buckit' and value='root'") {
				t.Errorf("default folder lookup is not scoped by root and app property: %s", query)
			}
			if created.Load() {
				io.WriteString(w, `{"files":[{"id":"default-folder"}]}`)
			} else {
				io.WriteString(w, `{"files":[]}`)
			}
		case "POST /drive/v3/files":
			var file drive.File
			if err := json.NewDecoder(r.Body).Decode(&file); err != nil || file.Name != "Buckit Backups" ||
				file.MimeType != driveFolderType || file.AppProperties["buckit"] != "root" || created.Swap(true) {
				t.Error("default folder should be created and tagged only once")
			}
			io.WriteString(w, `{"id":"default-folder"}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	s := Settings{Secrets: Secrets{DriveID: "mock-client", DriveSecret: "mock-secret", DriveRefresh: "mock-refresh"}}
	for i := range 2 {
		target, err := newDrive(ctx, "", s)
		if err != nil {
			t.Fatal(err)
		}
		if folder := target.(*driveTarget).folder; folder != "default-folder" {
			t.Errorf("open %d: got folder %q", i, folder)
		}
	}
}
