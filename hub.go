package main

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed web/index.html
var indexHTML []byte

const (
	keepFor   = 7 * 24 * time.Hour
	spareDisk = 5 << 30
	maxText   = 256 << 10
)

type known struct {
	Name string `json:"name"`
	OS   string `json:"os"`
	Seen int64  `json:"seen"`
}

type sub struct {
	dev, kind string
	dirty     map[string]bool
	devices   bool
	wake      chan struct{}
}

type live struct {
	Transfer
	changed chan struct{} // closed and replaced whenever the transfer changes
	uploads map[int]*upload
	moved   time.Time // last time the receiver made progress
}

type upload struct {
	stop    func() // h.mu must be held
	stopped bool
	done    chan struct{}
}

type hub struct {
	dir, dist string
	who       resolver
	stall     time.Duration
	mu        sync.Mutex
	devices   map[string]*known
	transfers map[string]*live
	subs      map[*sub]bool
}

func newHub(dir, dist string, who resolver) (*hub, error) {
	h := &hub{dir: dir, dist: dist, who: who, stall: 8 * time.Second,
		devices: map[string]*known{}, transfers: map[string]*live{}, subs: map[*sub]bool{}}
	if err := os.MkdirAll(filepath.Join(dir, "t"), 0o700); err != nil {
		return nil, err
	}
	if b, err := os.ReadFile(filepath.Join(dir, "devices.json")); err == nil {
		if err := json.Unmarshal(b, &h.devices); err != nil {
			return nil, fmt.Errorf("devices.json: %w", err)
		}
	}
	metas, _ := filepath.Glob(filepath.Join(dir, "t", "*", "meta.json"))
	for _, p := range metas {
		t := &live{changed: make(chan struct{}), uploads: map[int]*upload{}, moved: time.Now()}
		b, err := os.ReadFile(p)
		if err == nil {
			err = json.Unmarshal(b, &t.Transfer)
		}
		if err != nil || t.ID != filepath.Base(filepath.Dir(p)) {
			log.Printf("skipping %s: %v", p, err)
			continue
		}
		if !t.over() {
			for i := range t.Files {
				t.Files[i].Hub = 0
				if st, err := os.Stat(h.blob(t.ID, i)); err == nil {
					t.Files[i].Hub = st.Size()
				}
			}
			t.refresh()
		}
		h.transfers[t.ID] = t
	}
	return h, nil
}

func (h *hub) tdir(id string) string        { return filepath.Join(h.dir, "t", id) }
func (h *hub) blob(id string, i int) string { return filepath.Join(h.tdir(id), strconv.Itoa(i)) }

func writeJSON(p string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := os.WriteFile(p+".tmp", b, 0o600); err != nil {
		return err
	}
	return os.Rename(p+".tmp", p)
}

// --- state changes; h.mu is held ---

func (h *hub) save(t *live) {
	if err := writeJSON(filepath.Join(h.tdir(t.ID), "meta.json"), &t.Transfer); err != nil {
		log.Printf("save %s: %v", t.ID, err)
	}
}

func (h *hub) touch(t *live) {
	t.refresh()
	close(t.changed)
	t.changed = make(chan struct{})
	for s := range h.subs {
		if s.dev == t.From || s.dev == t.To {
			s.dirty[t.ID] = true
			s.poke()
		}
	}
}

func (s *sub) poke() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (h *hub) pokeDevices() {
	for s := range h.subs {
		s.devices = true
		s.poke()
	}
}

func (h *hub) finish(t *live, state, msg string) {
	if t.over() {
		return
	}
	t.State, t.Error, t.Finished, t.Direct = state, msg, time.Now().UnixMilli(), ""
	for _, u := range t.uploads {
		u.stop()
	}
	for i := range t.Files {
		if state == "delivered" {
			t.Files[i].Got = t.Files[i].Size
		}
		os.Remove(h.blob(t.ID, i))
	}
	h.save(t)
	h.touch(t)
}

func (h *hub) relay(t *live) {
	if t.over() || t.Relay {
		return
	}
	if !h.room(t.total()) {
		h.finish(t, "failed", "The VPS is too full to hold this")
		return
	}
	t.Relay = true
	h.save(t)
	h.touch(t)
}

func (h *hub) room(n int64) bool {
	var s syscall.Statfs_t
	if syscall.Statfs(h.dir, &s) != nil {
		return true
	}
	return int64(s.Bavail)*int64(s.Bsize) > n+spareDisk
}

// receiving reports whether an app or agent that saves files by itself is connected.
func (h *hub) receiving(dev string) bool {
	for s := range h.subs {
		if s.dev == dev && (s.kind == "app" || s.kind == "agent") {
			return true
		}
	}
	return false
}

func (h *hub) view(t *live, dev string) Transfer {
	v := t.Transfer
	v.Files = slices.Clone(v.Files)
	if dev != t.To {
		v.Direct = ""
	}
	return v
}

func (h *hub) deviceList(me string) []Device {
	on := map[string]bool{}
	for s := range h.subs {
		on[s.dev] = on[s.dev] || s.kind != "send"
	}
	out := []Device{}
	for id, k := range h.devices {
		out = append(out, Device{id, k.Name, k.OS, on[id], id == me})
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out
}

func (h *hub) list(dev string) []Transfer {
	out := []Transfer{}
	for _, t := range h.transfers {
		if t.From == dev || t.To == dev {
			out = append(out, h.view(t, dev))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created > out[j].Created })
	return out
}

func (h *hub) appVersion() int {
	b, _ := os.ReadFile(filepath.Join(h.dist, "app-version"))
	n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return n
}

// --- background work ---

func (h *hub) run(ctx context.Context) {
	tick := time.NewTicker(h.stall / 4)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		now := time.Now()
		h.mu.Lock()
		for id, t := range h.transfers {
			switch {
			case t.over():
				if now.Sub(time.UnixMilli(t.Finished)) > keepFor {
					h.drop(id)
				}
			case now.Sub(time.UnixMilli(t.Created)) > keepFor:
				h.finish(t, "failed", "Expired after 7 days")
			case !t.Relay && len(t.Files) > 0 && now.Sub(t.moved) > h.stall:
				h.relay(t) // the direct route is not working
			}
		}
		h.mu.Unlock()
	}
}

func (h *hub) drop(id string) {
	delete(h.transfers, id)
	os.RemoveAll(h.tdir(id))
}

// --- HTTP ---

type httpErr struct {
	code int
	msg  string
}

func (e httpErr) Error() string { return e.msg }

var errGone = httpErr{409, "This transfer is already finished"}

func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(v)
}

func (h *hub) handler() http.Handler {
	api := http.NewServeMux()
	on := func(pattern string, f func(w http.ResponseWriter, r *http.Request, me node) error) {
		api.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			ip, _, _ := net.SplitHostPort(r.RemoteAddr)
			me, ok := h.who.lookup(ip)
			if !ok {
				http.Error(w, "This device is not on your tailnet account", 403)
				return
			}
			// A custom header forces a CORS preflight, which we never grant, so
			// other websites cannot act through the user's browser.
			if r.Method != "GET" && r.Header.Get("X-Drop") == "" {
				http.Error(w, "missing X-Drop header", 403)
				return
			}
			if err := f(w, r, me); err != nil {
				var he httpErr
				if !errors.As(err, &he) {
					log.Printf("%s %s: %v", r.Method, r.URL.Path, err)
					he = httpErr{500, "Something went wrong on the VPS"}
				}
				http.Error(w, he.msg, he.code)
			}
		})
	}
	on("GET /{$}", func(w http.ResponseWriter, r *http.Request, _ node) error {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; img-src data:; frame-ancestors 'none'")
		w.Write(indexHTML)
		return nil
	})
	on("GET /dl/{name}", func(w http.ResponseWriter, r *http.Request, _ node) error {
		name := filepath.Base(r.PathValue("name"))
		if _, err := os.Stat(filepath.Join(h.dist, name)); name == "drop.apk" && err != nil {
			// This hub has not built its own app, so offer the public one.
			http.Redirect(w, r, "https://github.com/AbdullahSoulat/drop/releases/latest/download/drop.apk", http.StatusFound)
			return nil
		}
		if strings.HasSuffix(name, ".apk") {
			w.Header().Set("Content-Type", "application/vnd.android.package-archive")
			w.Header().Set("Content-Disposition", `attachment; filename="drop.apk"`)
		}
		w.Header().Set("Cache-Control", "no-cache")
		http.ServeFile(w, r, filepath.Join(h.dist, name))
		return nil
	})
	on("GET /api/events", h.events)
	on("POST /api/me", h.rename)
	on("POST /api/transfers", h.create)
	on("DELETE /api/transfers/{id}", h.remove)
	on("PUT /api/transfers/{id}/files/{i}", h.put)
	on("GET /api/transfers/{id}/files/{i}", h.get)
	on("POST /api/transfers/{id}/{verb}", h.act)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Refuse unknown host names, which defeats DNS rebinding.
		host := r.Host
		if a, _, err := net.SplitHostPort(host); err == nil {
			host = a
		}
		if _, err := netip.ParseAddr(strings.Trim(host, "[]")); err != nil && !slices.Contains(h.who.hosts(), strings.ToLower(host)) {
			http.Error(w, "unknown host", 421)
			return
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		api.ServeHTTP(w, r)
	})
}

func (h *hub) register(me node) *known {
	k := h.devices[me.ID]
	if k == nil {
		k = &known{Name: me.Name, OS: me.OS}
		h.devices[me.ID] = k
	}
	return k
}

func (h *hub) saveDevices() {
	if err := writeJSON(filepath.Join(h.dir, "devices.json"), h.devices); err != nil {
		log.Printf("save devices: %v", err)
	}
}

func (h *hub) rename(w http.ResponseWriter, r *http.Request, me node) error {
	var in struct{ Name string }
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in); err != nil {
		return httpErr{400, "bad request"}
	}
	name := strings.Join(strings.Fields(in.Name), " ")
	if name == "" || len([]rune(name)) > 40 {
		return httpErr{400, "Use a name of 1 to 40 characters"}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, k := range h.devices {
		if id != me.ID && strings.EqualFold(k.Name, name) {
			return httpErr{409, "Another device already has that name"}
		}
	}
	h.register(me).Name = name
	h.saveDevices()
	h.pokeDevices()
	reply(w, map[string]string{"name": name})
	return nil
}

func (h *hub) events(w http.ResponseWriter, r *http.Request, me node) error {
	kind := r.URL.Query().Get("kind")
	if !slices.Contains([]string{"app", "agent", "web", "send"}, kind) {
		return httpErr{400, "bad kind"}
	}
	s := &sub{dev: me.ID, kind: kind, dirty: map[string]bool{}, wake: make(chan struct{}, 1)}
	h.mu.Lock()
	if kind != "send" {
		h.register(me).Seen = time.Now().UnixMilli()
		h.saveDevices()
	}
	h.subs[s] = true
	first := State{h.deviceList(me.ID), h.list(me.ID), h.appVersion()}
	h.pokeDevices()
	s.devices = false
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.subs, s)
		h.pokeDevices()
		h.mu.Unlock()
	}()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	rc := http.NewResponseController(w)
	send := func(ev string, v any) error {
		b, _ := json.Marshal(v)
		rc.SetWriteDeadline(time.Now().Add(45 * time.Second))
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev, b); err != nil {
			return err
		}
		return rc.Flush()
	}
	if send("state", first) != nil {
		return nil
	}
	// Sparse heartbeats: they let a phone notice a dead link without
	// waking its radio often.
	beat := time.NewTicker(2 * time.Minute)
	defer beat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return nil
		case <-beat.C:
			if send("ping", 0) != nil {
				return nil
			}
			continue
		case <-s.wake:
		}
		var ts []Transfer
		var ds []Device
		h.mu.Lock()
		for id := range s.dirty {
			if t := h.transfers[id]; t != nil {
				ts = append(ts, h.view(t, me.ID))
			}
		}
		clear(s.dirty)
		if s.devices {
			ds, s.devices = h.deviceList(me.ID), false
		}
		h.mu.Unlock()
		if ds != nil && send("devices", ds) != nil {
			return nil
		}
		for _, t := range ts {
			if send("transfer", t) != nil {
				return nil
			}
		}
		select { // coalesce progress bursts
		case <-r.Context().Done():
			return nil
		case <-time.After(150 * time.Millisecond):
		}
	}
}

func (h *hub) create(w http.ResponseWriter, r *http.Request, me node) error {
	var in NewTransfer
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&in); err != nil {
		return httpErr{400, "bad request"}
	}
	if (in.Text == "") == (len(in.Files) == 0) || len(in.Text) > maxText || len(in.Files) > 2000 {
		return httpErr{400, "Send either text or files (up to 2000)"}
	}
	t := &live{changed: make(chan struct{}), uploads: map[int]*upload{}, moved: time.Now()}
	t.Text, t.Files = in.Text, []File{}
	for _, f := range in.Files {
		if f.Size < 0 || f.Size > 1<<50 {
			return httpErr{400, "bad file size"}
		}
		t.Files = append(t.Files, File{Name: cleanName(f.Name), Size: f.Size, Mime: f.Mime})
	}
	b := make([]byte, 16)
	rand.Read(b)
	t.ID, t.Created, t.From, t.To = hex.EncodeToString(b), time.Now().UnixMilli(), me.ID, in.To
	if in.Port > 0 && in.Port < 65536 && in.Token != "" {
		if _, err := hex.DecodeString(in.Token); err != nil {
			return httpErr{400, "bad token"}
		}
		ip, _, _ := net.SplitHostPort(r.RemoteAddr)
		t.Direct = fmt.Sprintf("http://%s/%s/", net.JoinHostPort(ip, strconv.Itoa(in.Port)), in.Token)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	to := h.devices[in.To]
	if to == nil {
		return httpErr{404, "That device has not been set up with Drop"}
	}
	if in.To == me.ID {
		return httpErr{400, "That is this device"}
	}
	t.ToName, t.FromName = to.Name, me.Name
	if k := h.devices[me.ID]; k != nil {
		t.FromName = k.Name
	}
	t.Relay = len(t.Files) > 0 && (t.Direct == "" || !h.receiving(t.To))
	if t.Relay && !h.room(t.total()) {
		return httpErr{507, "The VPS is too full to hold this"}
	}
	if err := os.Mkdir(h.tdir(t.ID), 0o700); err != nil {
		return err
	}
	h.transfers[t.ID] = t
	h.touch(t)
	h.save(t)
	reply(w, h.view(t, me.ID))
	return nil
}

// find returns a transfer the device takes part in; h.mu is held.
func (h *hub) find(r *http.Request, me node) (*live, error) {
	t := h.transfers[r.PathValue("id")]
	if t == nil || (t.From != me.ID && t.To != me.ID) {
		return nil, httpErr{404, "No such transfer"}
	}
	return t, nil
}

func (h *hub) findFile(r *http.Request, me node) (*live, int, error) {
	t, err := h.find(r, me)
	if err != nil {
		return nil, 0, err
	}
	i, err := strconv.Atoi(r.PathValue("i"))
	if err != nil || i < 0 || i >= len(t.Files) {
		return nil, 0, httpErr{404, "No such file"}
	}
	if t.over() {
		return nil, 0, errGone
	}
	return t, i, nil
}

func (h *hub) remove(w http.ResponseWriter, r *http.Request, me node) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	t, err := h.find(r, me)
	if err != nil {
		return err
	}
	if !t.over() {
		return httpErr{409, "Cancel it first"}
	}
	h.drop(t.ID)
	reply(w, true)
	return nil
}

func (h *hub) act(w http.ResponseWriter, r *http.Request, me node) error {
	var in struct {
		File  int
		Bytes int64
		Via   string
		Error string
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in); err != nil && err != io.EOF {
		return httpErr{400, "bad request"}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	t, err := h.find(r, me)
	if err != nil {
		return err
	}
	verb := r.PathValue("verb")
	if t.over() {
		if verb == "done" && t.State == "delivered" { // retried after a lost reply
			reply(w, h.view(t, me.ID))
			return nil
		}
		return errGone
	}
	if verb != "cancel" && me.ID != t.To {
		return httpErr{403, "Only the receiver can do that"}
	}
	if in.Via == "direct" || in.Via == "hub" {
		t.Via = in.Via
	}
	switch verb {
	case "cancel":
		if in.Error != "" {
			h.finish(t, "failed", in.Error[:min(len(in.Error), 200)])
		} else {
			h.finish(t, "cancelled", "")
		}
	case "progress":
		if in.File < 0 || in.File >= len(t.Files) || in.Bytes < 0 || in.Bytes > t.Files[in.File].Size {
			return httpErr{400, "bad progress"}
		}
		t.Files[in.File].Got, t.moved = in.Bytes, time.Now()
		h.touch(t)
	case "relay":
		h.relay(t)
	case "done":
		h.finish(t, "delivered", "")
	default:
		return httpErr{404, "unknown action"}
	}
	reply(w, h.view(t, me.ID))
	return nil
}

// put appends to a file at the given offset. A newer upload replaces an older
// one, so a sender can resume before the hub notices the old link died.
func (h *hub) put(w http.ResponseWriter, r *http.Request, me node) error {
	rc := http.NewResponseController(w)
	u := &upload{done: make(chan struct{})}
	// The flag matters when no read is blocked: the next one would otherwise
	// move the deadline forward again and miss the request to stop.
	u.stop = func() {
		u.stopped = true
		rc.SetReadDeadline(time.Now().Add(-time.Second))
	}
	defer close(u.done)

	var t *live
	var i int
	for {
		h.mu.Lock()
		var err error
		if t, i, err = h.findFile(r, me); err == nil && me.ID != t.From {
			err = httpErr{403, "Only the sender can do that"}
		}
		if err != nil {
			h.mu.Unlock()
			return err
		}
		old := t.uploads[i]
		if old == nil {
			t.uploads[i] = u
			h.mu.Unlock()
			break
		}
		old.stop()
		h.mu.Unlock()
		<-old.done
	}
	// Runs before close(u.done), so waiters find the slot free.
	defer func() {
		h.mu.Lock()
		delete(t.uploads, i)
		h.mu.Unlock()
	}()

	h.mu.Lock()
	have, size := t.Files[i].Hub, t.Files[i].Size
	h.mu.Unlock()
	if off, err := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64); err != nil || off != have {
		w.Header().Set("X-Have", strconv.FormatInt(have, 10))
		return httpErr{416, "wrong offset"}
	}
	f, err := os.OpenFile(h.blob(t.ID, i), os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	buf := make([]byte, 256<<10)
	for have < size {
		h.mu.Lock()
		if t.over() {
			h.mu.Unlock()
			return errGone
		}
		if u.stopped {
			h.mu.Unlock()
			return httpErr{400, "replaced by a newer upload"}
		}
		rc.SetReadDeadline(time.Now().Add(time.Minute))
		h.mu.Unlock()
		n, err := r.Body.Read(buf[:min(int64(len(buf)), size-have)])
		if n > 0 {
			if _, werr := f.WriteAt(buf[:n], have); werr != nil {
				f.Truncate(have)
				if errors.Is(werr, syscall.ENOSPC) {
					return httpErr{507, "The VPS is full"}
				}
				return werr
			}
			have += int64(n)
			h.mu.Lock()
			if !t.over() {
				t.Files[i].Hub = have
				h.touch(t)
			}
			h.mu.Unlock()
		}
		if err != nil && have < size {
			return httpErr{400, "upload interrupted"}
		}
	}
	if err := f.Sync(); err != nil {
		return err
	}
	reply(w, map[string]int64{"hub": have})
	return nil
}

// get streams a file, waiting for bytes that are still being uploaded.
func (h *hub) get(w http.ResponseWriter, r *http.Request, me node) error {
	h.mu.Lock()
	t, i, err := h.findFile(r, me)
	if err == nil && me.ID != t.To {
		err = httpErr{403, "Only the receiver can do that"}
	}
	if err != nil {
		h.mu.Unlock()
		return err
	}
	file, id := t.Files[i], t.ID
	h.mu.Unlock()

	off, ok := rangeStart(r.Header.Get("Range"), file.Size)
	if !ok {
		return httpErr{416, "bad range"}
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": file.Name}))
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Length", strconv.FormatInt(file.Size-off, 10))
	if off > 0 {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", off, file.Size-1, file.Size))
		w.WriteHeader(206)
	}
	rc := http.NewResponseController(w)
	rc.Flush()
	var f *os.File
	for off < file.Size {
		h.mu.Lock()
		have, over, changed := t.Files[i].Hub, t.over(), t.changed
		h.mu.Unlock()
		if over {
			panic(http.ErrAbortHandler)
		}
		if have <= off {
			select {
			case <-changed:
				continue
			case <-r.Context().Done():
				return nil
			}
		}
		if f == nil {
			if f, err = os.Open(h.blob(id, i)); err != nil {
				panic(http.ErrAbortHandler)
			}
			defer f.Close()
			if _, err := f.Seek(off, io.SeekStart); err != nil {
				panic(http.ErrAbortHandler)
			}
		}
		rc.SetWriteDeadline(time.Now().Add(time.Minute))
		n, err := io.CopyN(w, f, min(have-off, 1<<20))
		off += n
		if err != nil {
			panic(http.ErrAbortHandler)
		}
	}
	if r.URL.Query().Has("dl") && rc.Flush() == nil { // a browser cannot report back, so the last byte counts
		h.mu.Lock()
		defer h.mu.Unlock()
		if !t.over() {
			t.Via, t.Files[i].Got = "hub", file.Size
			for _, f := range t.Files {
				if f.Got < f.Size {
					h.touch(t)
					return nil
				}
			}
			h.finish(t, "delivered", "")
		}
	}
	return nil
}

// rangeStart understands the one form our clients and browsers resume with.
func rangeStart(s string, size int64) (int64, bool) {
	if s == "" {
		return 0, true
	}
	a, found := strings.CutPrefix(s, "bytes=")
	a, end, dash := strings.Cut(a, "-")
	n, err := strconv.ParseInt(a, 10, 64)
	if !found || !dash || err != nil || n < 0 || (n >= size && n != 0) {
		return 0, false
	}
	if end != "" {
		if e, err := strconv.ParseInt(end, 10, 64); err != nil || e < size-1 {
			return 0, false
		}
	}
	return n, true
}

// listen opens a TCP listener that gives up on peers which stop acknowledging
// data, so a phone that vanished is noticed within a minute.
func listen(addr string) (net.Listener, error) {
	lc := net.ListenConfig{
		KeepAliveConfig: net.KeepAliveConfig{Enable: true, Idle: 5 * time.Minute, Interval: 20 * time.Second, Count: 3},
		Control: func(_, _ string, c syscall.RawConn) error {
			return c.Control(func(fd uintptr) {
				syscall.SetsockoptInt(int(fd), syscall.IPPROTO_TCP, 0x12 /* TCP_USER_TIMEOUT */, 45000)
			})
		},
	}
	return lc.Listen(context.Background(), "tcp", addr)
}

func serveHub(addr, dir, dist string) error {
	h, err := newHub(dir, dist, &tailnet{})
	if err != nil {
		return err
	}
	return h.serve(addr)
}

func (h *hub) serve(addr string) error {
	l, err := listen(addr)
	if err != nil {
		return err
	}
	go h.run(context.Background())
	log.Printf("hub on http://%s", addr)
	return (&http.Server{Handler: h.handler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}).Serve(l)
}
