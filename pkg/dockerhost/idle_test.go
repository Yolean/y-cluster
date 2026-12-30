package dockerhost

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// reaperSandbox runs guest/idle.sh with date and systemctl stubbed and its
// paths, /proc/net included, in a temporary directory.
type reaperSandbox struct {
	t       *testing.T
	root    string
	now     int64
	sockets []string // lines of /proc/net/tcp and tcp6
	extra   []string // more environment
}

func newReaperSandbox(t *testing.T) *reaperSandbox {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	for _, d := range []string{bin, filepath.Join(root, "state"), filepath.Join(root, "net")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	stubs := map[string]string{
		"date":      "#!/bin/sh\necho \"$STUB_NOW\"\n",
		"systemctl": "#!/bin/sh\necho \"$*\" >> \"$STUB_SYSTEMCTL\"\n",
	}
	for name, body := range stubs {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script, err := guestFS.ReadFile("guest/idle.sh")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "idle.sh"), script, 0o755); err != nil {
		t.Fatal(err)
	}
	return &reaperSandbox{t: t, root: root, now: 1_790_000_000}
}

func (r *reaperSandbox) write(name, content string) {
	r.t.Helper()
	if err := os.WriteFile(filepath.Join(r.root, name), []byte(content), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

func (r *reaperSandbox) read(name string) string {
	b, _ := os.ReadFile(filepath.Join(r.root, name))
	return string(b)
}

func (r *reaperSandbox) run(args ...string) string {
	r.t.Helper()
	tables := map[string]string{"tcp": procNetHeader, "tcp6": procNetHeader}
	for _, s := range r.sockets {
		table := "tcp"
		if len(strings.Fields(s)[1]) > len("00000000:0000") {
			table = "tcp6"
		}
		tables[table] += s
	}
	for name, content := range tables {
		r.write(filepath.Join("net", name), content)
	}
	cmd := exec.Command("sh", append([]string{filepath.Join(r.root, "idle.sh")}, args...)...)
	cmd.Env = append(os.Environ(),
		"PATH="+filepath.Join(r.root, "bin")+":"+os.Getenv("PATH"),
		"STUB_NOW="+strconv.FormatInt(r.now, 10),
		"STUB_SYSTEMCTL="+filepath.Join(r.root, "systemctl.log"),
		"Y_DOCKERHOST_STATE_DIR="+filepath.Join(r.root, "state"),
		"Y_DOCKERHOST_REAPER_CONF="+filepath.Join(r.root, "reaper.conf"),
		"Y_DOCKERHOST_CONSOLE="+filepath.Join(r.root, "console"),
		"Y_DOCKERHOST_PROC_NET="+filepath.Join(r.root, "net"),
	)
	cmd.Env = append(cmd.Env, r.extra...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("idle.sh %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (r *reaperSandbox) poweredOff() bool {
	return strings.Contains(r.read("systemctl.log"), "poweroff")
}

const procNetHeader = "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"

func sock(local, remote, state string) string {
	return "   1: " + local + " " + remote + " " + state + " 00000000:00000000 02:00000A36 00000000     0        0 236 2 00000000200a319f 33 4 18 18 -1\n"
}

// 192.168.123.2 is the guest, 192.168.123.1 the host; 0016 is port 22,
// 0948 is 2376. State 01 is established, 0A listening, 06 time-wait.
var (
	mapped          = "0000000000000000FFFF0000"
	sshSession      = sock("027BA8C0:0016", "017BA8C0:9C40", "01")
	sshSessionV6    = sock(mapped+"027BA8C0:0016", mapped+"017BA8C0:9C40", "01")
	loopback        = sock("0100007F:A028", "0100007F:0948", "01")
	resolver        = sock("0100007F:A028", "3500007F:0035", "01") // 127.0.0.53
	loopbackV6      = sock("00000000000000000000000001000000:A028", "00000000000000000000000001000000:0948", "01")
	loopbackMapped  = sock(mapped+"0100007F:0948", mapped+"0100007F:A028", "01")
	listening       = sock("00000000:0948", "00000000:0000", "0A")
	closed          = sock("027BA8C0:0948", "017BA8C0:C822", "06")
	dockerClient    = sock("027BA8C0:0948", "017BA8C0:C822", "01")
	dockerClientV6  = sock(mapped+"027BA8C0:0948", mapped+"017BA8C0:C738", "01")
	registryToGuest = sock("027BA8C0:CEDC", "44465362:01BB", "01")
)

func TestIdleScript_Activity(t *testing.T) {
	r := newReaperSandbox(t)
	for _, tc := range []struct {
		sockets []string
		want    string
	}{
		{nil, "idle"},
		{[]string{sshSession, sshSessionV6, loopback, resolver, loopbackV6, loopbackMapped, listening, closed}, "idle"},
		{[]string{sshSession, dockerClient}, "busy"},
		{[]string{dockerClientV6}, "busy"},
		{[]string{registryToGuest}, "busy"},
	} {
		r.sockets = tc.sockets
		if got := r.run("status"); got != tc.want {
			t.Errorf("sockets %q: %s, want %s", tc.sockets, got, tc.want)
		}
	}
}

func TestIdleScript_Lease(t *testing.T) {
	r := newReaperSandbox(t)
	r.run("lease", "600", "3600")
	if got := strings.TrimSpace(r.read("state/lease")); got != strconv.FormatInt(r.now, 10) {
		t.Errorf("lease %q", got)
	}
	if got := r.read("reaper.conf"); got != "IDLE_TIMEOUT=600\nMAX_AGE=3600\n" {
		t.Errorf("reaper.conf %q", got)
	}
}

func TestIdleScript_Check(t *testing.T) {
	const idle, maxAge = 600, 86400
	for _, tc := range []struct {
		name     string
		created  int64 // seconds before now; 0 = not set up
		lease    int64 // seconds before now
		sockets  []string
		conf     string
		poweroff string // reason expected in the console, "" for none
	}{
		{"in use", 100, 7200, []string{dockerClient}, "", ""},
		{"leased recently", 7200, 60, []string{sshSession}, "", ""},
		{"idle past the timeout", 7200, 7200, []string{sshSession}, "", "idle for 7200s"},
		{"past the maximum age", maxAge + 1, 10, nil, "", "older than the maximum age"},
		{"past the maximum age but in use", maxAge + 1, 10, []string{dockerClient}, "", ""},
		{"not set up", 0, 7200, nil, "", ""},
		{"reaper off", 7200, 7200, nil, "IDLE_TIMEOUT=0\nMAX_AGE=0\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newReaperSandbox(t)
			conf := tc.conf
			if conf == "" {
				conf = "IDLE_TIMEOUT=" + strconv.Itoa(idle) + "\nMAX_AGE=" + strconv.Itoa(maxAge) + "\n"
			}
			r.write("reaper.conf", conf)
			if tc.created > 0 {
				r.write("state/created", strconv.FormatInt(r.now-tc.created, 10)+"\n")
			}
			r.write("state/lease", strconv.FormatInt(r.now-tc.lease, 10)+"\n")
			r.sockets = tc.sockets
			r.run("check")
			if tc.poweroff == "" {
				if r.poweredOff() {
					t.Fatalf("powered off: %s", r.read("console"))
				}
				return
			}
			if !r.poweredOff() {
				t.Fatal("did not power off")
			}
			if c := r.read("console"); !strings.Contains(c, tc.poweroff) {
				t.Errorf("console %q lacks %q", c, tc.poweroff)
			}
		})
	}
}

// Activity seen by one check keeps the guest up for the timeout after
// it, however old the lease.
func TestIdleScript_LastActiveCounts(t *testing.T) {
	r := newReaperSandbox(t)
	r.write("reaper.conf", "IDLE_TIMEOUT=600\nMAX_AGE=86400\n")
	r.write("state/created", strconv.FormatInt(r.now-7200, 10))
	r.write("state/lease", strconv.FormatInt(r.now-7200, 10))
	r.sockets = []string{dockerClient}
	r.run("check")
	r.sockets = nil
	r.now += 300
	r.run("check")
	if r.poweredOff() {
		t.Fatal("powered off 300s after the last activity")
	}
	r.now += 301
	r.run("check")
	if !r.poweredOff() {
		t.Fatal("still up 601s after the last activity")
	}
}

// The applecontainer guest has no systemd, and a guest without IPv6 no tcp6.
func TestIdleScript_WithoutSystemdOrIPv6(t *testing.T) {
	r := newReaperSandbox(t)
	r.write("off.sh", "echo off > \""+filepath.Join(r.root, "off")+"\"\n")
	r.extra = []string{"Y_DOCKERHOST_POWEROFF=sh " + filepath.Join(r.root, "off.sh"), "Y_DOCKERHOST_CONSOLE=/dev/null", "Y_DOCKERHOST_PROC_NET=" + filepath.Join(r.root, "net4")}
	r.write("reaper.conf", "IDLE_TIMEOUT=600\nMAX_AGE=86400\n")
	r.write("state/created", strconv.FormatInt(r.now-7200, 10))
	if err := os.Mkdir(filepath.Join(r.root, "net4"), 0o755); err != nil {
		t.Fatal(err)
	}
	r.write("net4/tcp", procNetHeader+dockerClient)
	if got := r.run("status"); got != "busy" {
		t.Fatalf("a docker client: %s", got)
	}
	r.write("net4/tcp", procNetHeader)
	if out := r.run("check"); !strings.Contains(out, "powering off, idle") {
		t.Errorf("output %q", out)
	}
	if r.read("off") == "" || r.poweredOff() {
		t.Error("must power off with the command it was given")
	}
}
