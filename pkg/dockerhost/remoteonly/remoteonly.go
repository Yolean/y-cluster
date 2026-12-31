// Package remoteonly is the authorization plugin of a dockerhost
// guest's dockerd: it refuses what works only when the client and the
// daemon share a machine, with an error that says what to do instead.
//
// Without it such a request succeeds and misleads. A bind mount of a
// client path mounts an empty directory the daemon just made in the
// guest, and a port published on 127.0.0.1 listens where no client is.
// The same code then fails on every other remote daemon, CI's included.
//
// It is a guardrail for portability, not a security boundary: whoever
// holds the client certificate is root in the guest.
package remoteonly

import (
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"path"
	"regexp"
	"strings"
)

// PluginName is the plugin's name in daemon.json. dockerd finds it
// through a socket of that name in its plugin directory.
const PluginName = "y-cluster-remote-only"

// request and response are docker's authorization plugin messages, the
// fields used here. dockerd sends RequestBody only for JSON bodies up
// to 1 MiB.
type request struct {
	RequestMethod string
	RequestURI    string `json:"RequestUri"`
	RequestBody   []byte
}

type response struct {
	Allow bool
	Msg   string `json:",omitempty"`
}

var createURI = regexp.MustCompile(`^(?:/v[0-9.]+)?/(containers|volumes)/create$`)

type createBody struct {
	// volumes/create
	DriverOpts map[string]string
	// containers/create
	HostConfig struct {
		Binds  []string
		Mounts []struct {
			Type, Source  string
			VolumeOptions *struct {
				DriverConfig *struct{ Options map[string]string }
			}
		}
		PortBindings map[string][]struct {
			HostIP string `json:"HostIp"`
		}
	}
}

// daemonPath reports paths that mean the daemon's own machine whatever
// the client's is: its socket (Testcontainers' Ryuk), and the kernel
// interfaces that clusters in containers mount.
func daemonPath(p string) bool {
	switch p {
	case "/var/run/docker.sock", "/run/docker.sock", "/lib/modules", "/dev", "/proc", "/sys":
		return true
	}
	return strings.HasPrefix(p, "/dev/") || strings.HasPrefix(p, "/proc/") || strings.HasPrefix(p, "/sys/")
}

func clientPath(p string) bool { return strings.HasPrefix(p, "/") && !daemonPath(path.Clean(p)) }

// refusal says why a request is refused, or is empty.
func refusal(r request) string {
	uri, _, _ := strings.Cut(r.RequestURI, "?")
	m := createURI.FindStringSubmatch(uri)
	if r.RequestMethod != http.MethodPost || m == nil {
		return ""
	}
	if len(r.RequestBody) == 0 {
		return "the request could not be checked for host paths: dockerd passes on JSON bodies up to 1 MiB only"
	}
	var b createBody
	if err := json.Unmarshal(r.RequestBody, &b); err != nil {
		return "the request could not be checked for host paths: " + err.Error()
	}
	if m[1] == "volumes" {
		return volumeRefusal(b.DriverOpts)
	}
	for _, bind := range b.HostConfig.Binds {
		if src, _, _ := strings.Cut(bind, ":"); clientPath(src) {
			return bindRefusal(src)
		}
	}
	for _, mount := range b.HostConfig.Mounts {
		if mount.Type == "bind" && clientPath(mount.Source) {
			return bindRefusal(mount.Source)
		}
		if o := mount.VolumeOptions; o != nil && o.DriverConfig != nil {
			if why := volumeRefusal(o.DriverConfig.Options); why != "" {
				return why
			}
		}
	}
	for port, bindings := range b.HostConfig.PortBindings {
		for _, pb := range bindings {
			if ip := net.ParseIP(pb.HostIP); ip != nil && ip.IsLoopback() {
				return fmt.Sprintf("port %s published on %s: the daemon is remote, so nothing on this machine reaches it there; leave out the address and connect to the host in DOCKER_HOST", port, pb.HostIP)
			}
		}
	}
	return ""
}

func bindRefusal(src string) string {
	return fmt.Sprintf("bind mount of host path %s: the daemon is remote and does not see this machine's files; copy them into the container or use a named volume", src)
}

func volumeRefusal(opts map[string]string) string {
	if device := opts["device"]; clientPath(device) {
		return fmt.Sprintf("volume on host path %s: the daemon is remote and does not see this machine's files; use a plain named volume", device)
	}
	return ""
}

// Handler serves docker's authorization plugin protocol.
func Handler() http.Handler {
	reply := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/vnd.docker.plugins.v1.2+json")
		_ = json.NewEncoder(w).Encode(v)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/Plugin.Activate", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, map[string][]string{"Implements": {"authz"}})
	})
	mux.HandleFunc("/AuthZPlugin.AuthZReq", func(w http.ResponseWriter, r *http.Request) {
		var q request
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			reply(w, response{Msg: "y-cluster dockerhost: " + err.Error()})
			return
		}
		if why := refusal(q); why != "" {
			log.Printf("refused %s %s: %s", q.RequestMethod, q.RequestURI, why)
			reply(w, response{Msg: "y-cluster dockerhost: " + why})
			return
		}
		reply(w, response{Allow: true})
	})
	mux.HandleFunc("/AuthZPlugin.AuthZRes", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, response{Allow: true})
	})
	return mux
}
