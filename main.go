// Drop sends files between one person's Tailscale devices.
package main

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const usage = `drop FILE... DEVICE      send files or folders
drop text DEVICE [TEXT]  send text or a link (reads stdin without TEXT)
drop devices             list devices
drop name NAME           rename this device
drop agent [-dir DIR]    receive files in the background
drop hub -listen ADDR -data DIR -dist DIR`

func main() {
	log.SetFlags(0)
	if len(os.Args) < 2 || os.Args[1] == "-h" || os.Args[1] == "--help" || os.Args[1] == "help" {
		fmt.Println(usage)
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var err error
	switch args := os.Args[2:]; os.Args[1] {
	case "hub":
		fs := flag.NewFlagSet("hub", flag.ExitOnError)
		addr, data, dist := fs.String("listen", "", "address"), fs.String("data", "", "data folder"), fs.String("dist", "", "downloads folder")
		fs.Parse(args)
		err = serveHub(*addr, *data, *dist)
	case "agent":
		fs := flag.NewFlagSet("agent", flag.ExitOnError)
		dir := fs.String("dir", downloads(), "where to save files")
		fs.Parse(args)
		err = agent(ctx, *dir)
	case "devices":
		var ds []Device
		if _, ds, err = connect(ctx); err == nil {
			for _, d := range ds {
				fmt.Printf("%-24s %-8s %s\n", d.Name, d.OS, status(d))
			}
		}
	case "name":
		var c *client
		if c, err = fromConfig(); err == nil {
			err = c.do(ctx, "POST", "/api/me", map[string]string{"name": strings.Join(args, " ")}, nil)
		}
	case "text":
		if len(args) == 0 {
			err = errors.New(usage)
			break
		}
		text := strings.Join(args[1:], " ")
		if text == "" {
			b, _ := io.ReadAll(io.LimitReader(os.Stdin, maxText+1))
			text = strings.TrimRight(string(b), "\n")
		}
		err = sendTo(ctx, args[0], text, nil)
	default:
		args = os.Args[1:]
		if len(args) < 2 {
			err = errors.New(usage)
			break
		}
		err = sendTo(ctx, args[len(args)-1], "", args[:len(args)-1])
	}
	if err != nil && ctx.Err() == nil {
		log.Fatal("drop: ", err)
	}
}

func status(d Device) string {
	switch {
	case d.Self:
		return "this device"
	case d.Online:
		return "online"
	}
	return "offline"
}

func fromConfig() (*client, error) {
	hub := os.Getenv("DROP_HUB")
	if hub == "" {
		dir, _ := os.UserConfigDir()
		b, err := os.ReadFile(filepath.Join(dir, "drop", "hub"))
		if err != nil {
			return nil, errors.New("no hub configured; run the install command from the Drop page")
		}
		hub = strings.TrimSpace(string(b))
	}
	return newClient(hub, net.ParseIP(os.Getenv("DROP_BIND")))
}

func connect(ctx context.Context) (*client, []Device, error) {
	c, err := fromConfig()
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var s State
	err = c.watchOnce(ctx, "send", func(ev string, b []byte) {
		if ev == "state" {
			json.Unmarshal(b, &s)
			cancel()
		}
	})
	if s.Devices == nil {
		return nil, nil, fmt.Errorf("cannot reach the hub: %w", err)
	}
	return c, s.Devices, nil
}

func pick(ds []Device, q string) (Device, error) {
	var hits []Device
	var names []string
	for _, d := range ds {
		if d.Self {
			continue
		}
		names = append(names, d.Name)
		if strings.EqualFold(d.Name, q) {
			return d, nil
		}
		if strings.Contains(strings.ToLower(d.Name), strings.ToLower(q)) {
			hits = append(hits, d)
		}
	}
	if len(hits) == 1 {
		return hits[0], nil
	}
	return Device{}, fmt.Errorf("no single device matches %q; you have: %s", q, strings.Join(names, ", "))
}

func sendTo(ctx context.Context, q, text string, files []string) error {
	c, ds, err := connect(ctx)
	if err != nil {
		return err
	}
	to, err := pick(ds, q)
	if err != nil {
		return err
	}
	var names []string
	for i, p := range files {
		st, err := os.Stat(p)
		if err != nil {
			return err
		}
		abs, _ := filepath.Abs(p)
		name := filepath.Base(abs)
		if st.IsDir() {
			tmp, err := os.CreateTemp("", "drop-*.zip")
			if err != nil {
				return err
			}
			defer os.Remove(tmp.Name())
			z := zip.NewWriter(tmp)
			err = errors.Join(z.AddFS(os.DirFS(p)), z.Close(), tmp.Close())
			if err != nil {
				return err
			}
			files[i], name = tmp.Name(), name+".zip"
		}
		names = append(names, name)
	}
	start := time.Now()
	t, err := c.send(ctx, to, text, files, names, func(t Transfer) {
		if len(t.Files) > 0 {
			bar(t, start)
		}
	})
	fmt.Fprint(os.Stderr, "\r\033[K")
	if err != nil {
		return err
	}
	switch {
	case t.State == "delivered":
		how := ""
		if len(files) > 0 {
			how = map[string]string{"direct": " (directly)", "hub": " (through the VPS)"}[t.Via]
		}
		fmt.Printf("✓ Delivered to %s%s\n", t.ToName, how)
	case t.over():
		if t.Error != "" {
			return errors.New(t.Error)
		}
		return errors.New("cancelled")
	case t.onHub():
		fmt.Printf("✓ Safe on the VPS. %s gets it when it is next online.\n", t.ToName)
	default: // interrupted, and our files are the only copy
		c.do(context.Background(), "POST", "/api/transfers/"+t.ID+"/cancel", nil, nil)
		return errors.New("cancelled")
	}
	return nil
}

func bar(t Transfer, start time.Time) {
	var hub, got int64
	for _, f := range t.Files {
		hub += f.Hub
		got += f.Got
	}
	total, n, what := max(t.total(), 1), got, "to "+t.ToName
	if hub > got {
		n, what = hub, "to the VPS"
	}
	const w = 24
	k := int(n * w / total)
	rate := float64(n) / max(time.Since(start).Seconds(), 0.1) / 1e6
	fmt.Fprintf(os.Stderr, "\r\033[K%s%s %3d%% %s  %.1f MB/s", strings.Repeat("█", k), strings.Repeat("░", w-k), n*100/total, what, rate)
}

// --- agent ---

func downloads() string {
	if b, err := exec.Command("xdg-user-dir", "DOWNLOAD").Output(); err == nil {
		if d := strings.TrimSpace(string(b)); d != "" && d != os.Getenv("HOME") {
			return d
		}
	}
	return filepath.Join(os.Getenv("HOME"), "Downloads")
}

func agent(ctx context.Context, dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	var c *client
	for { // Tailscale may come up after us
		var err error
		if c, err = fromConfig(); err == nil {
			break
		}
		log.Print(err)
		if !sleep(ctx, 10*time.Second) {
			return nil
		}
	}
	log.Printf("saving to %s", dir)
	r := &receiver{c: c, dir: dir, arrived: notify, active: map[string]context.CancelFunc{}, saved: map[string]bool{}}
	return r.run(ctx)
}

func (r *receiver) run(ctx context.Context) error {
	me := ""
	return r.c.watch(ctx, "agent", func(ev string, b []byte) {
		switch ev {
		case "state":
			var s State
			json.Unmarshal(b, &s)
			for _, d := range s.Devices {
				if d.Self {
					me = d.ID
				}
			}
			for _, t := range s.Transfers {
				r.see(ctx, me, t)
			}
		case "transfer":
			var t Transfer
			json.Unmarshal(b, &t)
			r.see(ctx, me, t)
		}
	})
}

func notify(t Transfer, paths []string) {
	title, body, action, run := "From "+t.FromName, t.Text, "Copy", copyText
	arg := t.Text
	if len(paths) > 0 {
		body, action, arg = filepath.Base(paths[0]), "Open", paths[0]
		run = func(s string) { exec.Command("xdg-open", s).Run() }
		if len(paths) > 1 {
			body, action, arg = fmt.Sprintf("%d files", len(paths)), "Show", filepath.Dir(paths[0])
		}
	} else if isLink(t.Text) {
		action, run = "Open", func(s string) { exec.Command("xdg-open", s).Run() }
	}
	log.Printf("%s: %s", title, strings.Join(paths, ", "))
	// Notification bodies may be parsed as markup.
	safe := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(body)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, "notify-send", "-a", "Drop", "-i", "folder-download", "--action=go="+action, "--", title, safe).Output()
	if err == nil && strings.TrimSpace(string(out)) == "go" {
		run(arg)
	}
}

func isLink(s string) bool {
	return (strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "http://")) && !strings.ContainsAny(s, " \n\t")
}

func copyText(s string) {
	for _, a := range [][]string{{"wl-copy"}, {"xclip", "-selection", "clipboard"}, {"xsel", "-ib"}} {
		cmd := exec.Command(a[0], a[1:]...)
		cmd.Stdin = strings.NewReader(s)
		if cmd.Run() == nil {
			return
		}
	}
}
