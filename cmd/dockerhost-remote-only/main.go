// Command dockerhost-remote-only runs inside a `y-cluster dockerhost`
// guest, as an authorization plugin of its dockerd (pkg/dockerhost/remoteonly).
// scripts/build-dockerhost-guest.sh builds it into what y-cluster embeds.
package main

import (
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/Yolean/y-cluster/pkg/dockerhost/remoteonly"
)

func main() {
	log.SetFlags(0)
	log.SetPrefix("dockerhost-remote-only: ")
	if len(os.Args) != 2 {
		log.Fatal("usage: dockerhost-remote-only SOCKET")
	}
	if err := serve(os.Args[1]); err != nil {
		log.Fatal(err)
	}
}

func serve(sock string) error {
	if err := os.MkdirAll(filepath.Dir(sock), 0o755); err != nil {
		return err
	}
	// Left by a process that was killed.
	if err := os.Remove(sock); err != nil && !os.IsNotExist(err) {
		return err
	}
	l, err := net.Listen("unix", sock)
	if err != nil {
		return err
	}
	if err := notifyReady(); err != nil {
		return err
	}
	srv := &http.Server{Handler: remoteonly.Handler(), ReadHeaderTimeout: 10 * time.Second}
	return srv.Serve(l)
}

// notifyReady is sd_notify(READY=1), for the unit's Type=notify: dockerd
// does not start without its plugin's socket.
func notifyReady() error {
	addr := os.Getenv("NOTIFY_SOCKET")
	if addr == "" {
		return nil
	}
	c, err := net.Dial("unixgram", addr)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	_, err = c.Write([]byte("READY=1"))
	return err
}
