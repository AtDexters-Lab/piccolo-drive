//go:build windows

package main

import (
	"crypto/rand"
	"encoding/base32"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"github.com/AtDexters-Lab/piccolo-drive/internal/win"
)

const product = "Piccolo Drive"

// settings are what the app remembers for one person on this computer.
type settings struct {
	Name   string  `json:"name"`
	Device string  `json:"device"` // tells this computer from others of the same person
	Letter string  `json:"letter"`
	Disks  []saved `json:"disks,omitempty"`

	NoProxies bool `json:"no_proxies,omitempty"` // somebody has switched them off
}

type saved struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Link string `json:"link"` // only this person on this computer can read it
}

func home() string { return filepath.Join(os.Getenv("LOCALAPPDATA"), product) }

func readSettings() (s settings) {
	err := patiently(func() error {
		b, err := os.ReadFile(filepath.Join(home(), "settings.json"))
		if err == nil {
			json.Unmarshal(b, &s)
		}
		return err
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Printf("the settings cannot be read: %v", err)
	}
	if s.Letter == "" {
		s.Letter = "P:"
	}
	if s.Device == "" {
		b := make([]byte, 5)
		rand.Read(b)
		pc, _ := os.Hostname()
		s.Device = strings.ToLower(pc + "-" + base32.StdEncoding.EncodeToString(b))
	}
	if s.Name == "" {
		if u, err := user.Current(); err == nil {
			s.Name = u.Name[strings.LastIndexByte(u.Name, '\\')+1:] // a local account without a full name comes as COMPUTER\name
		}
	}
	return s
}

func (s settings) write() error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(home(), 0o700); err != nil {
		return err
	}
	name := filepath.Join(home(), "settings.json")
	if err := os.WriteFile(name+".new", b, 0o600); err != nil {
		return err
	}
	return patiently(func() error { return os.Rename(name+".new", name) })
}

// patiently repeats what a virus scanner can stand in the way of for a moment.
func patiently(try func() error) error {
	for n := 0; ; n++ {
		if err := try(); err == nil || errors.Is(err, fs.ErrNotExist) || n == 60 {
			return err
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func blob(b []byte) windows.DataBlob { return windows.DataBlob{Size: uint32(len(b)), Data: &b[0]} }

func taken(b windows.DataBlob) string {
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(b.Data)))
	return string(unsafe.Slice(b.Data, b.Size))
}

// protect locks a link up, so that a copy of the settings opens nothing.
func protect(link string) (string, error) {
	in, out := blob([]byte(link)), windows.DataBlob{}
	if err := windows.CryptProtectData(&in, nil, nil, 0, nil, 1, &out); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString([]byte(taken(out))), nil
}

func unprotect(s string) (string, error) {
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(b) == 0 {
		return "", errors.New("the settings are damaged")
	}
	in, out := blob(b), windows.DataBlob{}
	if err := windows.CryptUnprotectData(&in, nil, nil, 0, nil, 1, &out); err != nil {
		return "", err
	}
	return taken(out), nil
}

const runKey = `Software\Microsoft\Windows\CurrentVersion\Run`

// atLogin reports whether the app starts together with Windows.
func atLogin() bool {
	k, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer k.Close()
	_, _, err = k.GetStringValue(product)
	return err == nil
}

func setAtLogin(on bool) error {
	k, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	if !on {
		return k.DeleteValue(product)
	}
	return k.SetStringValue(product, `"`+program()+`" -quiet`)
}

func set(root registry.Key, path, name, value string) error {
	k, _, err := registry.CreateKey(root, path, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	return k.SetStringValue(name, value)
}

// drop removes a key with everything in it.
func drop(root registry.Key, path string) {
	if k, err := registry.OpenKey(root, path, registry.ENUMERATE_SUB_KEYS); err == nil {
		names, _ := k.ReadSubKeyNames(-1)
		k.Close()
		for _, n := range names {
			drop(root, path+`\`+n)
		}
	}
	registry.DeleteKey(root, path)
}

func driveKey(letter string) string {
	return `Software\Classes\Applications\Explorer.exe\Drives\` + letter[:1]
}

// showIcon gives the drive our icon in File Explorer.
func showIcon(letter string, on bool) {
	if on {
		set(registry.CURRENT_USER, driveKey(letter)+`\DefaultIcon`, "", program()+",0")
	} else {
		drop(registry.CURRENT_USER, driveKey(letter))
	}
	win.DrivesChanged(letter)
}

func program() string {
	exe, _ := os.Executable()
	return exe
}

func windowsPath(p string) string { return strings.ReplaceAll(p, "/", `\`) }

// freeLetter returns the wanted letter, or the first free one from P on. A
// project remembers where its files are by the letter, so it should be the
// same one for the whole team.
func freeLetter(wanted string) string {
	used, _ := windows.GetLogicalDrives()
	order := wanted + "PQRSTUVWXYZONMLKJIHGFED"
	for _, c := range strings.ReplaceAll(order, ":", "") {
		if used&(1<<(c-'A')) == 0 {
			return string(c) + ":"
		}
	}
	return ""
}
