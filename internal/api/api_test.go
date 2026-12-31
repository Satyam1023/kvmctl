package api_test

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Satyam1023/kvmctl/internal/api"
	"github.com/Satyam1023/kvmctl/internal/vm"
	"github.com/Satyam1023/kvmctl/internal/vm/vmtest"
)

const token = "s3cret-token"

func newServer(t *testing.T) (*httptest.Server, *vmtest.Fake) {
	t.Helper()
	f := vmtest.New()
	h := api.New(vm.NewService(f), api.Options{
		Token:  token,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv, f
}

func do(t *testing.T, srv *httptest.Server, method, path, body string) (*http.Response, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if len(raw) > 0 && raw[0] == '{' {
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("bad JSON %q: %v", raw, err)
		}
	}
	return resp, out
}

func errCode(body map[string]any) string {
	e, _ := body["error"].(map[string]any)
	c, _ := e["code"].(string)
	return c
}

func TestAuth(t *testing.T) {
	srv, _ := newServer(t)
	cases := map[string]string{
		"no header":    "",
		"wrong token":  "Bearer nope",
		"wrong scheme": "Basic " + token,
	}
	for name, header := range cases {
		t.Run(name, func(t *testing.T) {
			req, _ := http.NewRequest("GET", srv.URL+"/v1/vms", nil)
			if header != "" {
				req.Header.Set("Authorization", header)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Errorf("status = %d, want 401", resp.StatusCode)
			}
			if resp.Header.Get("WWW-Authenticate") == "" {
				t.Error("missing WWW-Authenticate header")
			}
		})
	}
}

func TestHealthzNeedsNoAuth(t *testing.T) {
	srv, f := newServer(t)
	resp, err := http.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", resp.StatusCode)
	}

	f.ErrPing = errors.New("libvirt down")
	resp, err = http.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503 when libvirt is down", resp.StatusCode)
	}
}

func TestCreateGetListDelete(t *testing.T) {
	srv, _ := newServer(t)

	resp, body := do(t, srv, "POST", "/v1/vms", `{"name":"web-1","vcpus":2,"memory_mib":2048}`)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create status = %d, body %v", resp.StatusCode, body)
	}
	if loc := resp.Header.Get("Location"); loc != "/v1/vms/web-1" {
		t.Errorf("Location = %q", loc)
	}
	if body["name"] != "web-1" || body["vcpus"] != float64(2) || body["state"] != "running" {
		t.Errorf("create body = %v", body)
	}

	resp, body = do(t, srv, "GET", "/v1/vms/web-1", "")
	if resp.StatusCode != http.StatusOK || body["memory_mib"] != float64(2048) {
		t.Errorf("get: %d %v", resp.StatusCode, body)
	}

	resp, body = do(t, srv, "GET", "/v1/vms", "")
	vms, _ := body["vms"].([]any)
	if resp.StatusCode != http.StatusOK || len(vms) != 1 {
		t.Errorf("list: %d %v", resp.StatusCode, body)
	}

	resp, _ = do(t, srv, "DELETE", "/v1/vms/web-1", "")
	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("delete status = %d", resp.StatusCode)
	}
	resp, body = do(t, srv, "GET", "/v1/vms/web-1", "")
	if resp.StatusCode != http.StatusNotFound || errCode(body) != "not_found" {
		t.Errorf("get after delete: %d %v", resp.StatusCode, body)
	}
}

func TestEmptyListIsArrayNotNull(t *testing.T) {
	srv, _ := newServer(t)
	_, body := do(t, srv, "GET", "/v1/vms", "")
	if _, ok := body["vms"].([]any); !ok {
		t.Errorf("vms = %#v, want []", body["vms"])
	}
}

func TestCreateErrors(t *testing.T) {
	cases := []struct {
		name, body string
		status     int
		code       string
	}{
		{"invalid name", `{"name":"Bad_Name"}`, 400, "invalid_argument"},
		{"malformed json", `{"name":`, 400, "invalid_argument"},
		{"unknown field", `{"name":"ok","cpus":2}`, 400, "invalid_argument"},
		{"trailing data", `{"name":"ok"}{"name":"x"}`, 400, "invalid_argument"},
		{"wrong type", `{"name":"ok","vcpus":"two"}`, 400, "invalid_argument"},
		{"too large", `{"name":"ok","image":"` + strings.Repeat("a", 2<<20) + `"}`, 413, "too_large"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := newServer(t)
			resp, body := do(t, srv, "POST", "/v1/vms", tc.body)
			if resp.StatusCode != tc.status || errCode(body) != tc.code {
				t.Errorf("got %d %q, want %d %q (body %v)", resp.StatusCode, errCode(body), tc.status, tc.code, body)
			}
		})
	}
}

func TestCreateConflict(t *testing.T) {
	srv, f := newServer(t)
	f.Foreign["win2k22"] = true
	resp, body := do(t, srv, "POST", "/v1/vms", `{"name":"win2k22"}`)
	if resp.StatusCode != http.StatusConflict || errCode(body) != "already_exists" {
		t.Errorf("got %d %v", resp.StatusCode, body)
	}
}

func TestInternalErrorsDoNotLeakDetails(t *testing.T) {
	srv, f := newServer(t)
	f.ErrCreate = errors.New("virStorageVolCreateXML: /var/lib/libvirt/images: permission denied")
	resp, body := do(t, srv, "POST", "/v1/vms", `{"name":"web-1"}`)
	if resp.StatusCode != http.StatusInternalServerError || errCode(body) != "internal" {
		t.Fatalf("got %d %v", resp.StatusCode, body)
	}
	if msg := body["error"].(map[string]any)["message"].(string); strings.Contains(msg, "/var/lib") {
		t.Errorf("internal detail leaked: %q", msg)
	}
	if resp.Header.Get("X-Request-ID") == "" {
		t.Error("missing X-Request-ID")
	}
}

func TestPowerActions(t *testing.T) {
	srv, f := newServer(t)
	f.Put(vm.VM{Name: "v", State: vm.StateStopped})

	resp, body := do(t, srv, "POST", "/v1/vms/v/start", "")
	if resp.StatusCode != http.StatusOK || body["state"] != "running" {
		t.Errorf("start: %d %v", resp.StatusCode, body)
	}
	resp, body = do(t, srv, "POST", "/v1/vms/v/start", "")
	if resp.StatusCode != http.StatusConflict || errCode(body) != "failed_precondition" {
		t.Errorf("start twice: %d %v", resp.StatusCode, body)
	}
	resp, _ = do(t, srv, "POST", "/v1/vms/v/reboot", "")
	if resp.StatusCode != http.StatusAccepted {
		t.Errorf("reboot: %d", resp.StatusCode)
	}
	resp, _ = do(t, srv, "POST", "/v1/vms/v/stop", "")
	if resp.StatusCode != http.StatusAccepted {
		t.Errorf("graceful stop: %d", resp.StatusCode)
	}
	resp, _ = do(t, srv, "POST", "/v1/vms/v/stop?force=true", "")
	if resp.StatusCode != http.StatusOK {
		t.Errorf("force stop: %d", resp.StatusCode)
	}
	resp, body = do(t, srv, "POST", "/v1/vms/v/stop?force=maybe", "")
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("bad force value: %d %v", resp.StatusCode, body)
	}
}

func TestSnapshots(t *testing.T) {
	srv, f := newServer(t)
	f.Put(vm.VM{Name: "v", State: vm.StateRunning})

	resp, body := do(t, srv, "POST", "/v1/vms/v/snapshots", `{"name":"s1","description":"before upgrade"}`)
	if resp.StatusCode != http.StatusCreated || body["name"] != "s1" {
		t.Fatalf("create snapshot: %d %v", resp.StatusCode, body)
	}
	resp, body = do(t, srv, "GET", "/v1/vms/v/snapshots", "")
	snaps, _ := body["snapshots"].([]any)
	if resp.StatusCode != http.StatusOK || len(snaps) != 1 {
		t.Errorf("list snapshots: %d %v", resp.StatusCode, body)
	}
	resp, _ = do(t, srv, "POST", "/v1/vms/v/snapshots/s1/revert", "")
	if resp.StatusCode != http.StatusOK {
		t.Errorf("revert: %d", resp.StatusCode)
	}
	resp, _ = do(t, srv, "POST", "/v1/vms/v/snapshots/nope/revert", "")
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("revert missing: %d", resp.StatusCode)
	}
	resp, _ = do(t, srv, "DELETE", "/v1/vms/v/snapshots/s1", "")
	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("delete snapshot: %d", resp.StatusCode)
	}
}

func TestMethodNotAllowed(t *testing.T) {
	srv, _ := newServer(t)
	resp, _ := do(t, srv, "PUT", "/v1/vms", "")
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("status = %d, want 405", resp.StatusCode)
	}
}
