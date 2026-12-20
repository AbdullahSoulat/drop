//go:build testhub

package main

import (
	"log"
	"os"
	"time"
)

type loopback struct{}

func (loopback) lookup(ip string) (node, bool) {
	n, ok := map[string]node{"127.0.0.2": {"A", "alpha", "android"}, "127.0.0.3": {"B", "beta", "android"}, "127.0.0.1": {"W", "laptop", "linux"}}[ip]
	return n, ok
}
func (loopback) hosts() []string { return nil }

// init replaces main: testhub ADDR DIR
func init() {
	h, err := newHub(os.Args[2], os.Args[2], loopback{})
	if err != nil {
		log.Fatal(err)
	}
	h.stall = 2 * time.Second
	log.Fatal(h.serve(os.Args[1]))
}
