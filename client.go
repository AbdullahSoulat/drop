package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

type client struct {
	hub  string
	bind net.IP // our tailnet address
	http *http.Client
}

func newClient(hubURL string, bind net.IP) (*client, error) {
	u, err := url.Parse(hubURL)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("bad hub address %q", hubURL)
	}
	if bind == nil { // the address the OS would use to reach the hub
		c, err := net.Dial("udp", u.Host)
		if err != nil {
			return nil, fmt.Errorf("cannot reach the hub, is Tailscale on? (%w)", err)
		}
		bind = c.LocalAddr().(*net.UDPAddr).IP
		c.Close()
	}
	d := &net.Dialer{Timeout: 5 * time.Second, LocalAddr: &net.TCPAddr{IP: bind}}
	return &client{hub: strings.TrimRight(hubURL, "/"), bind: bind,
		http: &http.Client{Transport: &http.Transport{DialContext: d.DialContext, MaxIdleConnsPerHost: 4, IdleConnTimeout: 30 * time.Second}}}, nil
}

func (c *client) do(ctx context.Context, method, path string, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	b, _ := json.Marshal(in)
	req, err := http.NewRequestWithContext(ctx, method, c.hub+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("X-Drop", "1")
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return statusErr(res)
	}
	if out != nil {
		return json.NewDecoder(res.Body).Decode(out)
	}
	io.Copy(io.Discard, res.Body)
	return nil
}

func statusErr(res *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(res.Body, 500))
	return httpErr{res.StatusCode, strings.TrimSpace(string(b))}
}

// permanent reports hub answers that retrying cannot change.
func permanent(err error) bool {
	var he httpErr
	return errors.As(err, &he) && he.code >= 400 && he.code < 500 && he.code != 416 && he.code != 400
}

func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// watch follows the hub's event stream, reconnecting until ctx ends.
func (c *client) watch(ctx context.Context, kind string, on func(ev string, data []byte)) error {
	wait := time.Second
	for ctx.Err() == nil {
		err := c.watchOnce(ctx, kind, func(ev string, b []byte) { wait = time.Second; on(ev, b) })
		if permanent(err) {
			return err
		}
		sleep(ctx, wait)
		wait = min(wait*2, 30*time.Second)
	}
	return ctx.Err()
}

func (c *client) watchOnce(ctx context.Context, kind string, on func(string, []byte)) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	idle := time.AfterFunc(5*time.Minute, cancel)
	defer idle.Stop()
	req, _ := http.NewRequestWithContext(ctx, "GET", c.hub+"/api/events?kind="+kind, nil)
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return statusErr(res)
	}
	r, ev := bufio.NewReader(res.Body), ""
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return err
		}
		idle.Reset(5 * time.Minute)
		line = strings.TrimRight(line, "\r\n")
		if s, ok := strings.CutPrefix(line, "event: "); ok {
			ev = s
		} else if s, ok := strings.CutPrefix(line, "data: "); ok {
			on(ev, []byte(s))
		}
	}
}

// --- sending ---

// source serves local files straight to the receiver, under a secret path.
type source struct {
	token string
	port  int
	srv   *http.Server
}

func newSource(bind net.IP, files []string) (*source, error) {
	l, err := net.Listen("tcp", net.JoinHostPort(bind.String(), "0"))
	if err != nil {
		return nil, err
	}
	b := make([]byte, 16)
	rand.Read(b)
	s := &source{token: hex.EncodeToString(b), port: l.Addr().(*net.TCPAddr).Port}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /"+s.token+"/{i}", func(w http.ResponseWriter, r *http.Request) {
		i, err := strconv.Atoi(r.PathValue("i"))
		if err != nil || i < 0 || i >= len(files) {
			http.NotFound(w, r)
			return
		}
		f, err := os.Open(files[i])
		if err != nil {
			http.Error(w, "cannot read file", 500)
			return
		}
		defer f.Close()
		w.Header().Set("Content-Type", "application/octet-stream")
		http.ServeContent(w, r, "", time.Time{}, f)
	})
	s.srv = &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go s.srv.Serve(l)
	return s, nil
}

// upload pushes every file to the hub, resuming after interruptions.
func (c *client) upload(ctx context.Context, t Transfer, files []string) error {
	for i, p := range files {
		have, wait := t.Files[i].Hub, time.Second
		for have < t.Files[i].Size {
			n, err := c.putFrom(ctx, t.ID, i, p, have, t.Files[i].Size)
			if err == nil {
				break
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if permanent(err) || errors.Is(err, errChanged) {
				return err
			}
			if n > have {
				wait = time.Second
			}
			have = max(n, 0)
			if !sleep(ctx, wait) {
				return ctx.Err()
			}
			wait = min(wait*2, 20*time.Second)
		}
	}
	return nil
}

var errChanged = errors.New("the file changed or became unreadable while sending")

// putFrom returns the offset to resume from when it fails.
func (c *client) putFrom(ctx context.Context, id string, i int, p string, off, size int64) (int64, error) {
	f, err := os.Open(p)
	if err != nil {
		return off, errChanged
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || st.Size() != size {
		return off, errChanged
	}
	f.Seek(off, io.SeekStart)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stall := time.AfterFunc(time.Minute, cancel)
	defer stall.Stop()
	body := &tick{r: io.LimitReader(f, size-off), on: func(int) { stall.Reset(time.Minute) }}
	req, _ := http.NewRequestWithContext(ctx, "PUT", fmt.Sprintf("%s/api/transfers/%s/files/%d?offset=%d", c.hub, id, i, off), io.NopCloser(body))
	req.ContentLength = size - off
	req.Header.Set("X-Drop", "1")
	res, err := c.http.Do(req)
	if err != nil {
		return off, err // the next try learns the real offset from a 416
	}
	defer res.Body.Close()
	if res.StatusCode == 200 {
		io.Copy(io.Discard, res.Body)
		return size, nil
	}
	if n, err := strconv.ParseInt(res.Header.Get("X-Have"), 10, 64); err == nil {
		off = n
	}
	return off, statusErr(res)
}

type tick struct {
	r  io.Reader
	on func(int)
}

func (t *tick) Read(b []byte) (int, error) {
	n, err := t.r.Read(b)
	if n > 0 {
		t.on(n)
	}
	return n, err
}

// send offers the files directly and uploads them when the hub asks. It
// returns once the receiver has everything, or, when waitDelivery is false
// and the receiver is away, once the hub holds everything.
func (c *client) send(ctx context.Context, to Device, text string, files []string, names []string, show func(Transfer)) (Transfer, error) {
	in := NewTransfer{To: to.ID, Text: text, Files: []File{}}
	for i, p := range files {
		st, err := os.Stat(p)
		if err != nil {
			return Transfer{}, err
		}
		in.Files = append(in.Files, File{Name: names[i], Size: st.Size()})
	}
	if len(files) > 0 {
		if src, err := newSource(c.bind, files); err == nil {
			defer src.srv.Close()
			in.Port, in.Token = src.port, src.token
		}
	}
	var t Transfer
	if err := c.do(ctx, "POST", "/api/transfers", in, &t); err != nil {
		return t, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var mu sync.Mutex
	var result error
	uploading, away := false, !to.Online
	see := func(n Transfer) {
		if n.ID != t.ID {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		t = n
		show(n)
		if n.over() || (away && n.onHub() && n.State == "stored") {
			cancel()
			return
		}
		if n.Relay && !uploading && !n.onHub() {
			uploading = true
			go func() {
				if err := c.upload(ctx, n, files); err != nil && ctx.Err() == nil {
					mu.Lock()
					result = err
					mu.Unlock()
					c.do(context.Background(), "POST", "/api/transfers/"+n.ID+"/cancel", map[string]string{"error": err.Error()}, nil)
					cancel()
				}
			}()
		}
	}
	see(t)
	err := c.watch(ctx, "send", func(ev string, b []byte) {
		switch ev {
		case "state":
			var s State
			json.Unmarshal(b, &s)
			for _, n := range s.Transfers {
				see(n)
			}
		case "transfer":
			var n Transfer
			json.Unmarshal(b, &n)
			see(n)
		}
	})
	mu.Lock()
	defer mu.Unlock()
	if result != nil {
		return t, result
	}
	if permanent(err) {
		return t, err
	}
	return t, nil
}

// --- receiving ---

type receiver struct {
	c       *client
	dir     string
	arrived func(t Transfer, paths []string)
	mu      sync.Mutex
	active  map[string]context.CancelFunc
	saved   map[string]bool
}

// see starts receiving a transfer, or stops if it was cancelled.
func (r *receiver) see(ctx context.Context, me string, t Transfer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if t.To != me {
		return
	}
	stop, busy := r.active[t.ID]
	if t.over() {
		if busy && t.State != "delivered" {
			stop()
		}
		return
	}
	if busy || r.saved[t.ID] {
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	r.active[t.ID] = cancel
	go func() {
		paths, err := r.receive(ctx, t)
		cancel()
		r.mu.Lock()
		delete(r.active, t.ID)
		r.saved[t.ID] = err == nil
		r.mu.Unlock()
		if err == nil {
			r.arrived(t, paths)
		}
	}()
}

func (r *receiver) part(id string, i int) string {
	return filepath.Join(r.dir, fmt.Sprintf(".drop-%s-%d.part", id, i))
}

func (r *receiver) receive(ctx context.Context, t Transfer) ([]string, error) {
	via, direct := "direct", t.Direct
	var paths []string
	for i := range t.Files {
		var err error
		if direct, err = r.fetch(ctx, t, i, direct); err != nil {
			if context.Cause(ctx) == context.Canceled {
				for j := range t.Files {
					os.Remove(r.part(t.ID, j))
				}
			}
			return nil, err
		}
		if direct == "" {
			via = "hub"
		}
	}
	for i, f := range t.Files { // only complete transfers appear in the folder
		p, err := place(r.part(t.ID, i), filepath.Join(r.dir, cleanName(f.Name)))
		if err != nil {
			return paths, err
		}
		paths = append(paths, p)
	}
	for wait := time.Second; ; wait = min(wait*2, 30*time.Second) {
		err := r.c.do(ctx, "POST", "/api/transfers/"+t.ID+"/done", map[string]string{"via": via}, nil)
		if err == nil || permanent(err) || !sleep(ctx, wait) {
			return paths, nil // the files are here either way
		}
	}
}

// place moves a finished file to a free name without replacing anything.
func place(from, to string) (string, error) {
	ext := filepath.Ext(to)
	base, p := strings.TrimSuffix(to, ext), to
	for n := 1; ; n++ {
		err := os.Link(from, p)
		if err == nil {
			return p, os.Remove(from)
		}
		if !errors.Is(err, os.ErrExist) {
			if _, serr := os.Lstat(p); serr == nil {
				return "", err
			}
			return p, os.Rename(from, p) // file system without hard links
		}
		p = fmt.Sprintf("%s (%d)%s", base, n, ext)
	}
}

// fetch downloads one file, resuming from whichever source works. It returns
// the direct URL, or "" once that route has been given up on.
func (r *receiver) fetch(ctx context.Context, t Transfer, i int, direct string) (string, error) {
	f, err := os.OpenFile(r.part(t.ID, i), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return direct, err
	}
	defer f.Close()
	size := t.Files[i].Size
	off, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return direct, err
	}
	if off > size {
		off = 0
		f.Truncate(0)
	}
	fails, wait := 0, time.Second
	for off < size {
		u, via := direct+strconv.Itoa(i), "direct"
		if direct == "" {
			u, via = fmt.Sprintf("%s/api/transfers/%s/files/%d", r.c.hub, t.ID, i), "hub"
			if err := r.c.do(ctx, "POST", "/api/transfers/"+t.ID+"/relay", nil, nil); permanent(err) {
				return direct, err
			}
		}
		before := off
		off, err = r.stream(ctx, t.ID, i, u, via, f, off, size)
		if ctx.Err() != nil {
			return direct, ctx.Err()
		}
		if err == nil {
			continue
		}
		if errors.Is(err, errDisk) {
			r.c.do(ctx, "POST", "/api/transfers/"+t.ID+"/cancel", map[string]string{"error": "The receiver could not save the file"}, nil)
			return direct, err
		}
		if off > before {
			fails, wait = 0, time.Second
		}
		if fails++; direct != "" && fails >= 2 {
			direct, wait = "", 0
		} else if direct == "" && permanent(err) {
			return direct, err
		}
		if !sleep(ctx, wait) {
			return direct, ctx.Err()
		}
		wait = min(max(wait*2, time.Second), 20*time.Second)
	}
	return direct, f.Sync()
}

var errDisk = errors.New("cannot write file")

func (r *receiver) stream(ctx context.Context, id string, i int, u, via string, f *os.File, off, size int64) (int64, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	limit := time.Minute
	if via == "direct" {
		limit = 10 * time.Second
	}
	stall := time.AfterFunc(limit, cancel)
	defer stall.Stop()
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return off, err
	}
	if off > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", off))
	}
	res, err := r.c.http.Do(req)
	if err != nil {
		return off, err
	}
	defer res.Body.Close()
	if (off == 0 && res.StatusCode != 200) || (off > 0 && res.StatusCode != 206) {
		return off, statusErr(res)
	}
	if res.ContentLength != size-off {
		return off, errors.New("the file changed on the sender")
	}
	// Report from the side so a slow hub never slows a direct transfer.
	reports := make(chan int64, 1)
	defer close(reports)
	go func() {
		for n := range reports {
			r.c.do(ctx, "POST", "/api/transfers/"+id+"/progress", map[string]any{"file": i, "bytes": n, "via": via}, nil)
		}
	}()
	buf, last := make([]byte, 256<<10), time.Time{}
	for off < size {
		n, err := res.Body.Read(buf)
		if n > 0 {
			stall.Reset(limit)
			if _, werr := f.WriteAt(buf[:n], off); werr != nil {
				return off, errDisk
			}
			off += int64(n)
			if time.Since(last) > 400*time.Millisecond {
				select {
				case reports <- off:
					last = time.Now()
				default:
				}
			}
		}
		if err != nil && off < size {
			return off, err
		}
	}
	return off, nil
}
