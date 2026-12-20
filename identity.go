package main

import (
	"context"
	"encoding/json"
	"os/exec"
	"strings"
	"sync"
	"time"
)

type node struct{ ID, Name, OS string }

// resolver maps a source address to one of the owner's devices. WireGuard
// authenticates tailnet source addresses, so no further login is needed.
type resolver interface {
	lookup(ip string) (node, bool)
	hosts() []string // names the hub may be addressed by
}

type tailnet struct {
	mu    sync.Mutex
	at    time.Time
	byIP  map[string]node
	names []string
}

type tsPeer struct {
	ID, HostName, DNSName, OS string
	UserID                    int64
	TailscaleIPs              []string
}

func (t *tailnet) refresh() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "tailscale", "status", "--json").Output()
	t.at = time.Now()
	if err != nil {
		return // keep the last good answer
	}
	var s struct {
		Self tsPeer
		Peer map[string]tsPeer
	}
	if json.Unmarshal(out, &s) != nil || s.Self.ID == "" {
		return
	}
	m := map[string]node{}
	add := func(p tsPeer) {
		if p.UserID != s.Self.UserID { // shared-in and tagged nodes are not ours
			return
		}
		name, _, _ := strings.Cut(p.DNSName, ".")
		if name == "" {
			name = p.HostName
		}
		for _, ip := range p.TailscaleIPs {
			m[ip] = node{p.ID, name, p.OS}
		}
	}
	add(s.Self)
	for _, p := range s.Peer {
		add(p)
	}
	full := strings.TrimSuffix(s.Self.DNSName, ".")
	short, _, _ := strings.Cut(full, ".")
	t.byIP, t.names = m, []string{full, short}
}

func (t *tailnet) lookup(ip string) (node, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	age := time.Since(t.at)
	if _, ok := t.byIP[ip]; age > 30*time.Second || (!ok && age > 2*time.Second) {
		t.refresh()
	}
	n, ok := t.byIP[ip]
	return n, ok
}

func (t *tailnet) hosts() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.names
}
