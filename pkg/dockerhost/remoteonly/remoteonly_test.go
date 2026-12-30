package remoteonly

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func ask(t *testing.T, method, uri, body string) response {
	t.Helper()
	// As dockerd spells it.
	msg, err := json.Marshal(map[string]any{"RequestMethod": method, "RequestUri": uri, "RequestBody": []byte(body), "User": ""})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	Handler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/AuthZPlugin.AuthZReq", bytes.NewReader(msg)))
	var res response
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatalf("%v: %s", err, w.Body)
	}
	return res
}

func TestRequests(t *testing.T) {
	const create = "/v1.54/containers/create?name=x"
	for _, tc := range []struct {
		name, method, uri, body, refused string
	}{
		{"plain container", "POST", create, `{"Image":"busybox","HostConfig":{"Binds":null,"PortBindings":{}}}`, ""},
		{"named volume", "POST", create, `{"HostConfig":{"Binds":["data:/data:ro"]}}`, ""},
		{"client path", "POST", create, `{"HostConfig":{"Binds":["data:/data","/Users/u/src:/src:ro"]}}`, "/Users/u/src"},
		{"client path without a version", "POST", "/containers/create", `{"HostConfig":{"Binds":["/home/u:/src"]}}`, "/home/u"},
		{"the daemon's socket", "POST", create, `{"HostConfig":{"Binds":["/var/run/docker.sock:/var/run/docker.sock:rw","/run/docker.sock:/s"]}}`, ""},
		{"kernel interfaces", "POST", create, `{"HostConfig":{"Binds":["/lib/modules:/lib/modules:ro","/sys/fs/cgroup:/sys/fs/cgroup","/dev/mapper:/dev/mapper","/proc:/host/proc"]}}`, ""},
		{"out of a kernel interface", "POST", create, `{"HostConfig":{"Binds":["/sys/../Users/u:/src"]}}`, "/Users/u"},
		{"a name that only starts like one", "POST", create, `{"HostConfig":{"Binds":["/development:/src"]}}`, "/development"},
		{"bind mount", "POST", create, `{"HostConfig":{"Mounts":[{"Type":"bind","Source":"/tmp/x","Target":"/x"}]}}`, "/tmp/x"},
		{"volume and tmpfs mounts", "POST", create, `{"HostConfig":{"Mounts":[{"Type":"volume","Source":"v","Target":"/v"},{"Type":"tmpfs","Target":"/t"}]}}`, ""},
		{"a volume over a client path", "POST", create, `{"HostConfig":{"Mounts":[{"Type":"volume","Target":"/v","VolumeOptions":{"DriverConfig":{"Name":"local","Options":{"type":"none","o":"bind","device":"/Users/u"}}}}]}}`, "/Users/u"},
		{"random port", "POST", create, `{"HostConfig":{"PortBindings":{"80/tcp":[{"HostIp":"","HostPort":""}]}}}`, ""},
		{"every address", "POST", create, `{"HostConfig":{"PortBindings":{"80/tcp":[{"HostIp":"0.0.0.0","HostPort":"8080"}]}}}`, ""},
		{"loopback port", "POST", create, `{"HostConfig":{"PortBindings":{"80/tcp":[{"HostIp":"127.0.0.1","HostPort":"8080"}]}}}`, "80/tcp published on 127.0.0.1"},
		{"IPv6 loopback port", "POST", create, `{"HostConfig":{"PortBindings":{"80/tcp":[{"HostIp":"::1","HostPort":"8080"}]}}}`, "published on ::1"},
		{"volume", "POST", "/v1.54/volumes/create", `{"Name":"v","DriverOpts":null}`, ""},
		{"volume on a client path", "POST", "/v1.54/volumes/create", `{"DriverOpts":{"type":"none","o":"bind","device":"/Users/u"}}`, "/Users/u"},
		{"tmpfs and nfs volumes", "POST", "/v1.54/volumes/create", `{"DriverOpts":{"type":"nfs","o":"addr=10.0.0.1","device":":/export"}}`, ""},
		{"a body dockerd did not pass on", "POST", create, ``, "could not be checked"},
		{"a body that does not parse", "POST", create, `{"HostConfig":[]}`, "could not be checked"},
		{"other requests", "POST", "/v1.54/containers/abc/start", ``, ""},
		{"a container named create", "GET", "/v1.54/containers/create/json", ``, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := ask(t, tc.method, tc.uri, tc.body)
			if res.Allow != (tc.refused == "") {
				t.Fatalf("%+v", res)
			}
			if tc.refused != "" && (!strings.HasPrefix(res.Msg, "y-cluster dockerhost: ") || !strings.Contains(res.Msg, tc.refused)) {
				t.Errorf("message %q, want %q", res.Msg, tc.refused)
			}
		})
	}
}

func TestHandshake(t *testing.T) {
	for path, want := range map[string]string{
		"/Plugin.Activate":      `{"Implements":["authz"]}`,
		"/AuthZPlugin.AuthZRes": `{"Allow":true}`,
	} {
		w := httptest.NewRecorder()
		Handler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}")))
		if got := strings.TrimSpace(w.Body.String()); got != want {
			t.Errorf("%s: %s", path, got)
		}
	}
}
