package main

import (
	"path"
	"strings"
	"unicode"
)

// File is one file of a transfer. Hub counts bytes held by the hub, Got bytes
// the receiver has reported.
type File struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
	Mime string `json:"mime,omitempty"`
	Hub  int64  `json:"hub"`
	Got  int64  `json:"got"`
}

type Transfer struct {
	ID       string `json:"id"`
	From     string `json:"from"`
	FromName string `json:"fromName"`
	To       string `json:"to"`
	ToName   string `json:"toName"`
	Created  int64  `json:"created"`
	Finished int64  `json:"finished,omitempty"`
	Text     string `json:"text,omitempty"`
	Files    []File `json:"files"`
	// waiting, uploading, receiving, stored; then delivered, cancelled or failed.
	State  string `json:"state"`
	Relay  bool   `json:"relay"`            // the sender should upload to the hub
	Direct string `json:"direct,omitempty"` // base URL on the sender; shown only to the receiver
	Via    string `json:"via,omitempty"`    // direct or hub
	Error  string `json:"error,omitempty"`
}

func (t *Transfer) over() bool {
	return t.State == "delivered" || t.State == "cancelled" || t.State == "failed"
}

func (t *Transfer) onHub() bool {
	for _, f := range t.Files {
		if f.Hub < f.Size {
			return false
		}
	}
	return true
}

func (t *Transfer) refresh() {
	if t.over() {
		return
	}
	var hub, got int64
	for _, f := range t.Files {
		hub += f.Hub
		got += f.Got
	}
	switch {
	case got > 0:
		t.State = "receiving"
	case t.onHub():
		t.State = "stored"
	case hub > 0:
		t.State = "uploading"
	default:
		t.State = "waiting"
	}
}

func (t *Transfer) total() (n int64) {
	for _, f := range t.Files {
		n += f.Size
	}
	return
}

type Device struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	OS     string `json:"os"`
	Online bool   `json:"online"`
	Self   bool   `json:"self"`
}

type State struct {
	Devices   []Device   `json:"devices"`
	Transfers []Transfer `json:"transfers"`
	App       int        `json:"app,omitempty"` // newest Android app version
}

type NewTransfer struct {
	To    string `json:"to"`
	Text  string `json:"text,omitempty"`
	Files []File `json:"files"`
	Port  int    `json:"port,omitempty"`  // sender's direct server
	Token string `json:"token,omitempty"` // its secret path
}

// cleanName reduces a sender-supplied name to a safe single path element.
func cleanName(s string) string {
	s = path.Base(strings.ReplaceAll(s, "\\", "/"))
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || strings.ContainsRune(`/:*?"<>|`, r) || unicode.Is(unicode.Bidi_Control, r) {
			return '_'
		}
		return r
	}, s)
	s = strings.TrimLeft(strings.TrimSpace(s), ".")
	for len(s) > 180 {
		ext := path.Ext(s)
		if len(ext) > 20 {
			ext = ""
		}
		r := []rune(strings.TrimSuffix(s, ext))
		s = string(r[:len(r)*3/4]) + ext
	}
	if s == "" {
		return "file"
	}
	return s
}
