package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeNet map[string]node

func (f fakeNet) lookup(ip string) (node, bool) { n, ok := f[ip]; return n, ok }
func (f fakeNet) hosts() []string               { return []string{"vps"} }

var devs = fakeNet{"127.0.0.2": {"A", "alpha", "linux"}, "127.0.0.3": {"B", "beta", "linux"}, "127.0.0.4": {"C", "gamma", "linux"}}

type rig struct {
	t    *testing.T
	h    *hub
	addr string
	srv  *http.Server
	dir  string
}

func (g *rig) start() {
	h, err := newHub(g.dir, g.dir, devs)
	if err != nil {
		g.t.Fatal(err)
	}
	h.stall = 600 * time.Millisecond
	addr := g.addr
	if addr == "" {
		addr = "127.0.0.1:0"
	}
	l, err := listen(addr)
	if err != nil {
		g.t.Fatal(err)
	}
	g.h, g.addr = h, l.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	g.srv = &http.Server{Handler: h.handler()}
	go h.run(ctx)
	go g.srv.Serve(l)
	srv := g.srv
	g.t.Cleanup(func() { cancel(); srv.Close() })
}

func newRig(t *testing.T) *rig {
	g := &rig{t: t, dir: t.TempDir()}
	g.start()
	for id, n := range map[string]string{"A": "alpha", "B": "beta", "C": "gamma"} {
		g.h.devices[id] = &known{Name: n}
	}
	g.h.saveDevices()
	return g
}

func (g *rig) client(ip string) *client {
	c, err := newClient("http://"+g.addr, net.ParseIP(ip))
	if err != nil {
		g.t.Fatal(err)
	}
	return c
}

func (g *rig) online(id string) {
	g.t.Helper()
	until(g.t, func() bool { g.h.mu.Lock(); defer g.h.mu.Unlock(); return g.h.receiving(id) })
}

func until(t *testing.T, f func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if f() {
			return
		}
	}
	t.Fatal("timed out")
}

// receive runs an agent and returns its folder and arrivals.
func (g *rig) receive(c *client, dir string) chan []string {
	ch := make(chan []string, 10)
	r := &receiver{c: c, dir: dir, arrived: func(_ Transfer, p []string) { ch <- p }, active: map[string]context.CancelFunc{}, saved: map[string]bool{}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.run(ctx); close(done) }()
	g.t.Cleanup(func() { cancel(); <-done })
	return ch
}

func blob(t *testing.T, n int) (string, []byte) {
	b := make([]byte, n)
	r := rand.NewChaCha8([32]byte{byte(n)})
	r.Read(b)
	p := filepath.Join(t.TempDir(), "file.bin")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p, b
}

func same(t *testing.T, p string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(p)
	if err != nil || sha256.Sum256(got) != sha256.Sum256(want) {
		t.Fatalf("content differs: %d vs %d bytes, %v", len(got), len(want), err)
	}
}

func wait(t *testing.T, ch chan []string) []string {
	t.Helper()
	select {
	case p := <-ch:
		return p
	case <-time.After(30 * time.Second):
		t.Fatal("nothing arrived")
		return nil
	}
}

type tripper func(*http.Request) (*http.Response, error)

func (f tripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func ctxT(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestDirect(t *testing.T) {
	g := newRig(t)
	out := t.TempDir()
	os.WriteFile(filepath.Join(out, "x.bin"), []byte("mine"), 0o600)
	ch := g.receive(g.client("127.0.0.3"), out)
	g.online("B")
	p, b := blob(t, 30<<20)
	empty := filepath.Join(t.TempDir(), "e")
	os.WriteFile(empty, nil, 0o600)
	res, err := g.client("127.0.0.2").send(ctxT(t), Device{ID: "B", Online: true}, "", []string{p, empty}, []string{"x.bin", "empty.txt"}, func(Transfer) {})
	if err != nil || res.State != "delivered" || res.Via != "direct" || res.Relay {
		t.Fatalf("%+v %v", res, err)
	}
	got := wait(t, ch)
	if filepath.Base(got[0]) != "x (1).bin" || filepath.Base(got[1]) != "empty.txt" {
		t.Fatal(got)
	}
	same(t, got[0], b)
	if mine, _ := os.ReadFile(filepath.Join(out, "x.bin")); string(mine) != "mine" {
		t.Fatal("existing file was replaced")
	}
	if left, _ := filepath.Glob(filepath.Join(out, ".drop-*")); len(left) > 0 {
		t.Fatal("parts left behind", left)
	}
}

// The direct link dies part way and stays dead: the rest comes from the hub.
func TestDirectDiesThenHub(t *testing.T) {
	g := newRig(t)
	c := g.client("127.0.0.3")
	real, n := c.http.Transport, 0
	var mu sync.Mutex
	var ranges []string
	c.http.Transport = tripper(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == g.addr {
			if r.Method == "GET" && strings.Contains(r.URL.Path, "/files/") {
				mu.Lock()
				ranges = append(ranges, r.Header.Get("Range"))
				mu.Unlock()
			}
			return real.RoundTrip(r)
		}
		mu.Lock()
		n++
		first := n == 1
		mu.Unlock()
		if !first {
			return nil, errors.New("no route")
		}
		res, err := real.RoundTrip(r)
		if err == nil {
			res.Body = struct {
				io.Reader
				io.Closer
			}{io.MultiReader(io.LimitReader(res.Body, 5<<20), broken{}), res.Body}
		}
		return res, err
	})
	ch := g.receive(c, t.TempDir())
	g.online("B")
	p, b := blob(t, 12<<20)
	res, err := g.client("127.0.0.2").send(ctxT(t), Device{ID: "B", Online: true}, "", []string{p}, []string{"a"}, func(Transfer) {})
	if err != nil || res.State != "delivered" || res.Via != "hub" {
		t.Fatalf("%+v %v", res, err)
	}
	same(t, wait(t, ch)[0], b)
	if len(ranges) == 0 || ranges[0] != "bytes=5242880-" {
		t.Fatal("did not resume:", ranges)
	}
}

type broken struct{}

func (broken) Read([]byte) (int, error) { return 0, errors.New("cut") }

// Receiver away, hub restarts, receiver returns after the sender has left.
func TestStoreAndForward(t *testing.T) {
	g := newRig(t)
	p, b := blob(t, 9<<20)
	res, err := g.client("127.0.0.2").send(ctxT(t), Device{ID: "B"}, "", []string{p}, []string{"../../evil\n.bin"}, func(Transfer) {})
	if err != nil || res.State != "stored" {
		t.Fatalf("%+v %v", res, err)
	}
	g.srv.Close()
	g.start()
	out := t.TempDir()
	got := wait(t, g.receive(g.client("127.0.0.3"), out))
	if filepath.Dir(got[0]) != out {
		t.Fatal("escaped the folder", got)
	}
	same(t, got[0], b)
	until(t, func() bool { _, err := os.Stat(g.h.blob(res.ID, 0)); return os.IsNotExist(err) })
}

// The receiver downloads from the hub while the sender is still uploading,
// and the upload survives being cut.
func TestLiveRelayAndUploadResume(t *testing.T) {
	g := newRig(t)
	ch := g.receive(g.client("127.0.0.3"), t.TempDir())
	g.online("B")
	p, b := blob(t, 8<<20)
	a := g.client("127.0.0.2")
	var tr Transfer
	if err := a.do(ctxT(t), "POST", "/api/transfers", NewTransfer{To: "B", Files: []File{{Name: "a", Size: int64(len(b))}}}, &tr); err != nil || !tr.Relay {
		t.Fatal(tr, err)
	}
	pr, pw := io.Pipe()
	req, _ := http.NewRequest("PUT", a.hub+"/api/transfers/"+tr.ID+"/files/0?offset=0", pr)
	req.ContentLength, req.Header = int64(len(b)), http.Header{"X-Drop": {"1"}}
	go a.http.Do(req)
	pw.Write(b[:3<<20])
	until(t, func() bool { // receiver has bytes although the upload is unfinished
		g.h.mu.Lock()
		defer g.h.mu.Unlock()
		return g.h.transfers[tr.ID].Files[0].Got > 0
	})
	// The first upload hangs; a second one must take over at the right offset.
	if err := a.upload(ctxT(t), tr, []string{p}); err != nil {
		t.Fatal(err)
	}
	same(t, wait(t, ch)[0], b)
}

// The receiver is online but never starts: the hub must ask for an upload.
func TestStallTriggersRelay(t *testing.T) {
	g := newRig(t)
	go g.client("127.0.0.3").watchOnce(ctxT(t), "agent", func(string, []byte) {})
	g.online("B")
	p, _ := blob(t, 1<<20)
	ctx, cancel := context.WithCancel(ctxT(t))
	go g.client("127.0.0.2").send(ctx, Device{ID: "B", Online: true}, "", []string{p}, []string{"a"}, func(x Transfer) {
		if x.State == "stored" {
			cancel()
		}
	})
	select {
	case <-ctx.Done():
	case <-time.After(20 * time.Second):
		t.Fatal("never stored")
	}
}

func TestTextAndCancel(t *testing.T) {
	g := newRig(t)
	a := g.client("127.0.0.2")
	ch := g.receive(g.client("127.0.0.3"), t.TempDir())
	g.online("B")
	res, err := a.send(ctxT(t), Device{ID: "B", Online: true}, "hello", nil, nil, func(Transfer) {})
	if err != nil || res.State != "delivered" {
		t.Fatal(res, err)
	}
	wait(t, ch)
	var tr Transfer
	a.do(ctxT(t), "POST", "/api/transfers", NewTransfer{To: "C", Files: []File{{Name: "a", Size: 5}}}, &tr)
	if err := a.do(ctxT(t), "POST", "/api/transfers/"+tr.ID+"/cancel", nil, &tr); err != nil || tr.State != "cancelled" {
		t.Fatal(tr, err)
	}
	if _, err := a.putFrom(ctxT(t), tr.ID, 0, os.Args[0], 0, 5); err == nil {
		t.Fatal("upload to a cancelled transfer worked")
	}
}

func TestAccess(t *testing.T) {
	g := newRig(t)
	a, b, c := g.client("127.0.0.2"), g.client("127.0.0.3"), g.client("127.0.0.4")
	var tr Transfer
	if err := a.do(ctxT(t), "POST", "/api/transfers", NewTransfer{To: "B", Files: []File{{Name: "f", Size: 3}}, Port: 9, Token: "ab"}, &tr); err != nil {
		t.Fatal(err)
	}
	if tr.Direct != "" {
		t.Fatal("sender was shown the direct URL")
	}
	code := func(cl *client, method, path, host string, hdr bool) int {
		req, _ := http.NewRequest(method, cl.hub+path, bytes.NewReader([]byte("{}")))
		if host != "" {
			req.Host = host
		}
		if hdr {
			req.Header.Set("X-Drop", "1")
		}
		res, err := cl.http.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	p := "/api/transfers/" + tr.ID
	for _, x := range []struct {
		c            *client
		method, path string
		host         string
		hdr          bool
		want         int
	}{
		{c, "GET", p + "/files/0", "", true, 404},               // bystander
		{c, "POST", p + "/cancel", "", true, 404},               // bystander
		{a, "GET", p + "/files/0", "", true, 403},               // sender reading back
		{a, "POST", p + "/done", "", true, 403},                 // sender faking delivery
		{b, "PUT", p + "/files/0?offset=0", "", true, 403},      // receiver writing
		{a, "POST", p + "/cancel", "", false, 403},              // cross-site form post
		{a, "GET", "/", "evil.example", true, 421},              // DNS rebinding
		{a, "GET", "/", "vps:8484", true, 200},                  // MagicDNS name
		{g.client("127.0.0.9"), "GET", "/", "", true, 403},      // unknown device
		{a, "GET", "/dl/..%2f..%2fetc%2fpasswd", "", true, 400}, // traversal
		{b, "POST", p + "/done", "", true, 200},
	} {
		if got := code(x.c, x.method, x.path, x.host, x.hdr); got != x.want {
			t.Errorf("%s %s host=%q: got %d want %d", x.method, x.path, x.host, got, x.want)
		}
	}
}

func TestBrowserDownloadDelivers(t *testing.T) {
	g := newRig(t)
	p, b := blob(t, 1<<20)
	res, err := g.client("127.0.0.2").send(ctxT(t), Device{ID: "B"}, "", []string{p}, []string{"é.bin"}, func(Transfer) {})
	if err != nil {
		t.Fatal(err)
	}
	r, err := g.client("127.0.0.3").http.Get("http://" + g.addr + "/api/transfers/" + res.ID + "/files/0?dl=1")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(r.Body)
	if !bytes.Equal(got, b) || !strings.Contains(r.Header.Get("Content-Disposition"), "%C3%A9.bin") {
		t.Fatal("bad download", r.Header)
	}
	until(t, func() bool { g.h.mu.Lock(); defer g.h.mu.Unlock(); return g.h.transfers[res.ID].State == "delivered" })
}

func TestCleanName(t *testing.T) {
	for in, want := range map[string]string{"a.txt": "a.txt", "../x": "x", `c:\d\e.png`: "e.png", "..": "file", "": "file", ".bashrc": "bashrc", "a\x00b": "a_b", "/": "_"} {
		if got := cleanName(in); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
	if n := cleanName(strings.Repeat("é", 400) + ".jpeg"); len(n) > 180 || !strings.HasSuffix(n, ".jpeg") {
		t.Error(n)
	}
	b, _ := json.Marshal(Transfer{})
	if !strings.Contains(string(b), `"state"`) {
		t.Error("json")
	}
}

// A newer upload must displace one that is busy receiving data, every time.
func TestUploadTakeover(t *testing.T) {
	g := newRig(t)
	a := g.client("127.0.0.2")
	var tr Transfer
	if err := a.do(ctxT(t), "POST", "/api/transfers", NewTransfer{To: "B", Files: []File{{Name: "a", Size: 1 << 34}}}, &tr); err != nil {
		t.Fatal(err)
	}
	put := func(ctx context.Context, off int64, body io.Reader) (*http.Response, error) {
		req, _ := http.NewRequestWithContext(ctx, "PUT", fmt.Sprintf("%s/api/transfers/%s/files/0?offset=%d", a.hub, tr.ID, off), body)
		if body != http.NoBody {
			req.ContentLength = 1<<34 - off
		}
		req.Header.Set("X-Drop", "1")
		return a.http.Do(req)
	}
	have := func() int64 { g.h.mu.Lock(); defer g.h.mu.Unlock(); return g.h.transfers[tr.ID].Files[0].Hub }
	for range 40 {
		start, ended := have(), make(chan struct{})
		ctx, cancel := context.WithCancel(ctxT(t))
		go func() {
			defer close(ended)
			if res, err := put(ctx, start, endless{}); err == nil {
				res.Body.Close()
			}
		}()
		until(t, func() bool { return have() > start })
		quick, stop := context.WithTimeout(ctx, 5*time.Second)
		res, err := put(quick, -1, http.NoBody) // wrong offset: refused once it owns the slot
		if err != nil {
			cancel()
			t.Fatal("the old upload did not give way: ", err)
		}
		res.Body.Close()
		stop()
		cancel()
		<-ended
	}
}

type endless struct{}

func (endless) Read(b []byte) (int, error) { return min(len(b), 4096), nil }
