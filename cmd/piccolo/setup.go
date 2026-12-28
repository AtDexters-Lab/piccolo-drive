//go:build windows

package main

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"github.com/AtDexters-Lab/piccolo-drive/internal/win"
	"github.com/AtDexters-Lab/piccolo-drive/internal/words"
)

// The version is in one file, which make-resources.py reads too.
//
//go:embed version.txt
var versionFile string

var version = strings.TrimSpace(versionFile)

// The driver that lets a program show a drive in Windows: https://winfsp.dev
//
//go:embed winfsp.msi
var driver []byte

// The program that makes the small copies of films. tools/ffmpeg.sh builds it from
// the sources of FFmpeg and x264.
//
//go:embed ffmpeg.exe
var ffmpeg []byte

// The licences of all parts by others, and ours. They ask to come along with the
// program, so they lie beside it. make-licences.py collects them.
//
//go:embed licences.txt
var licences []byte

const (
	uninstallKey = `SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall\Piccolo Drive`
	driverKey    = `SOFTWARE\WinFsp`
)

func installedAt() string {
	return filepath.Join(os.Getenv("ProgramW6432"), product, product+".exe")
}

func ffmpegAt() string { return filepath.Join(filepath.Dir(installedAt()), "ffmpeg.exe") }

func licencesAt() string { return filepath.Join(filepath.Dir(installedAt()), "Licences.txt") }

func driverThere() bool {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, driverKey, registry.QUERY_VALUE|registry.WOW64_32KEY)
	if err != nil {
		return false
	}
	defer k.Close()
	dir, _, err := k.GetStringValue("InstallDir")
	if err != nil {
		return false
	}
	_, err = os.Stat(filepath.Join(dir, "bin", "winfsp-x64.dll"))
	return err == nil
}

// complete reports whether this very version is installed with all it needs.
func complete() bool {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, uninstallKey, registry.QUERY_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return false
	}
	defer k.Close()
	v, _, err := k.GetStringValue("DisplayVersion")
	if err != nil || v != version || !driverThere() {
		return false
	}
	_, err = os.Stat(installedAt())
	return err == nil
}

// install does the part that needs an administrator.
func install() error {
	if !driverThere() {
		if err := installDriver(); err != nil {
			return err
		}
	}
	// Without this the drive would be there only for programs with normal
	// rights, and it would have no recycle bin.
	k, _, err := registry.CreateKey(registry.LOCAL_MACHINE, driverKey, registry.SET_VALUE|registry.WOW64_32KEY)
	if err != nil {
		return err
	}
	defer k.Close()
	if err := k.SetDWordValue("MountUseMountmgrFromFSD", 1); err != nil {
		return err
	}
	to := installedAt()
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return err
	}
	if !strings.EqualFold(program(), to) {
		us, err := os.Open(program())
		if err != nil {
			return err
		}
		defer us.Close()
		if err := place(us, to); err != nil {
			return err
		}
	}
	if err := place(bytes.NewReader(ffmpeg), ffmpegAt()); err != nil {
		return err
	}
	if err := os.WriteFile(licencesAt(), licences, 0o644); err != nil {
		return err
	}
	if err := win.Shortcut(startMenu(), to, "", "Your team's disks in File Explorer"); err != nil {
		return err
	}
	u, _, err := registry.CreateKey(registry.LOCAL_MACHINE, uninstallKey, registry.SET_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return err
	}
	defer u.Close()
	fi, err := os.Stat(to)
	if err != nil {
		return err
	}
	for name, value := range map[string]string{
		"DisplayName": product, "DisplayVersion": version, "Publisher": "AtDexters Lab", "DisplayIcon": to + ",0",
		"InstallLocation": filepath.Dir(to), "UninstallString": `"` + to + `" -uninstall`,
	} {
		if err := u.SetStringValue(name, value); err != nil {
			return err
		}
	}
	u.SetDWordValue("EstimatedSize", uint32((fi.Size()+int64(len(ffmpeg)))>>10))
	u.SetDWordValue("NoModify", 1)
	u.SetDWordValue("NoRepair", 1)
	return nil
}

func installDriver() error {
	dir, err := os.MkdirTemp("", "piccolo-setup-") // the administrator's own folder
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	msi := filepath.Join(dir, "winfsp.msi")
	if err := os.WriteFile(msi, driver, 0o600); err != nil {
		return err
	}
	c := exec.Command(filepath.Join(os.Getenv("SystemRoot"), "System32", "msiexec.exe"), "/i", msi, "/qn", "/norestart", "/l*v", filepath.Join(os.TempDir(), "piccolo-driver.log"))
	c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	err = c.Run()
	var code *exec.ExitError
	if errors.As(err, &code) && (code.ExitCode() == 3010 || code.ExitCode() == 1641) {
		err = nil // it works right away; only a part of it wants a restart
	}
	if err != nil {
		return fmt.Errorf("the driver could not be installed: %w", err)
	}
	return nil
}

func startMenu() string {
	return filepath.Join(os.Getenv("ProgramData"), `Microsoft\Windows\Start Menu\Programs`, product+".lnk")
}

// place puts a program in its place, also if an older one is still ending.
func place(in io.Reader, to string) error {
	os.Remove(to + ".old")
	os.Rename(to, to+".old")
	out, err := os.OpenFile(to, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		os.Rename(to+".old", to)
		return err
	}
	_, err = io.Copy(out, in)
	if e := out.Close(); err == nil {
		err = e
	}
	if err != nil {
		os.Remove(to)
		os.Rename(to+".old", to)
		return err
	}
	os.Remove(to + ".old")
	return nil
}

// remove is the administrator's part of uninstalling. The driver stays: other
// programs may use it, and Windows lists it on its own.
func remove() error {
	os.Remove(startMenu())
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall`, registry.WRITE|registry.WOW64_64KEY)
	if err == nil {
		registry.DeleteKey(k, product)
		k.Close()
	}
	later := func(p string) {
		u, _ := windows.UTF16PtrFromString(p)
		windows.MoveFileEx(u, nil, windows.MOVEFILE_DELAY_UNTIL_REBOOT)
	}
	os.Remove(licencesAt())
	for _, p := range []string{ffmpegAt(), installedAt()} {
		os.Remove(p + ".old")
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			// It is running: it is this very program, for one. Windows allows a
			// new name, and deletes it when the computer starts the next time.
			if err := os.Rename(p, p+".old"); err != nil {
				return err
			}
			later(p + ".old")
		}
	}
	if dir := filepath.Dir(installedAt()); os.Remove(dir) != nil {
		later(dir)
	}
	return nil
}

// perUser sets up what belongs to one person: starting with Windows, and links
// on web pages that open the app.
func perUser() {
	if !strings.EqualFold(program(), installedAt()) {
		return
	}
	key := `Software\Classes\` + words.Scheme
	set(registry.CURRENT_USER, key, "", "URL:"+product)
	set(registry.CURRENT_USER, key, "URL Protocol", "")
	set(registry.CURRENT_USER, key+`\DefaultIcon`, "", program()+",0")
	set(registry.CURRENT_USER, key+`\shell\open\command`, "", `"`+program()+`" "%1"`)
}

// forget removes what the app has stored for this person.
func forget() {
	setAtLogin(false)
	drop(registry.CURRENT_USER, `Software\Classes\`+words.Scheme)
	for range 20 {
		if err := os.RemoveAll(home()); err == nil {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	log.Print("some files could not be deleted")
}

// again starts the installed program.
func again(given string) {
	c := exec.Command(installedAt())
	if given != "" {
		c.Args = append(c.Args, given)
	}
	if err := c.Start(); err != nil {
		log.Printf("starting the installed app: %v", err)
	}
}

// logTo writes down what happens. The parts that run as administrator have
// their own file.
func logTo(mode string) (end func()) {
	dir, name := home(), "log.txt"
	if mode == "-install" || mode == "-remove" {
		dir, name = os.TempDir(), "piccolo-setup.log"
	}
	os.MkdirAll(dir, 0o700)
	name = filepath.Join(dir, name)
	if fi, err := os.Stat(name); err == nil && fi.Size() > 2<<20 {
		os.Remove(name + ".old")
		os.Rename(name, name+".old")
	}
	f, err := os.OpenFile(name, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return func() {}
	}
	log.SetOutput(f)
	log.SetFlags(log.Ldate | log.Ltime | log.Lmicroseconds)
	return func() { log.SetOutput(io.Discard); f.Close() }
}
