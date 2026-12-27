package share

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
)

// ask sends a request that may never be answered.
func (d *disk) ask(ctx context.Context, method, path string, head ...string) (int, string, error) {
	req, err := http.NewRequestWithContext(ctx, method, d.web.URL+path, nil)
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Authorization", "Bearer key")
	req.Header.Set(wire.HeaderDevice, "raj-pc")
	for i := 0; i+1 < len(head); i += 2 {
		req.Header.Set(head[i], head[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), err
}

// The line breaks while the box waits for the disk to have a file, and the app
// asks again. It deletes its own copy when it hears that the file has arrived,
// so it must not hear that before the disk has it.
func TestArrivedMeansSafe(t *testing.T) {
	const id = "aaaaaaaaaaaaaaaaaaaa"
	for _, again := range []struct{ method, path string }{{"GET", "/v1/new/" + id}, {"POST", "/v1/new/" + id + "/done?size=4&have=4"}} {
		d := newDisk(t)
		d.must("", "POST", "/v1/new?size=4&id="+id+"&p=/work.aep", nil, nil)
		d.must("", "PUT", "/v1/new/"+id+"?at=0", []byte("work"), nil)
		var rounds atomic.Int32
		slow, sync := make(chan struct{}), d.s.safe.sync
		d.s.safe.sync = func() error {
			if rounds.Add(1) >= 2 { // the first is before the file moves, the second after that
				<-slow
			}
			return sync()
		}
		ctx, breaks := context.WithCancel(t.Context())
		go d.ask(ctx, "POST", "/v1/new/"+id+"/done?size=4&have=4")
		for rounds.Load() < 2 {
			time.Sleep(time.Millisecond)
		}
		breaks()
		patient, stop := context.WithTimeout(t.Context(), 500*time.Millisecond)
		if code, text, err := d.ask(patient, again.method, again.path); err == nil {
			t.Errorf("%s %s is answered with %d %s before the disk has it", again.method, again.path, code, text)
		}
		stop()
		close(slow)
		if code, text, err := d.ask(t.Context(), again.method, again.path); err != nil || code != 200 {
			t.Errorf("%s %s: %d %s (%v)", again.method, again.path, code, text, err)
		}
	}
}

// Raj's file is halfway to another place when the program is killed, and Mia's
// upload was about to land. His file has to go back to where it was.
func TestHalfwayWhenKilled(t *testing.T) {
	const his, hers = "rrrrrrrrrrrrrrrrrrrr", "mmmmmmmmmmmmmmmmmmmm"
	d := newDisk(t)
	d.must("", "POST", "/v1/mkdir?p=/Raj", nil, nil)
	if code := d.upload(his, "/Raj/x.txt", "raj's work", ""); code != "" {
		t.Fatal(code)
	}
	d.must("", "POST", "/v1/new?size=3&id="+hers+"&p=/mia.txt", nil, nil)
	d.must("", "PUT", "/v1/new/"+hers+"?at=0", []byte("mia"), nil)
	part := d.s.arrivals.get(hers).file(".data")
	for _, c := range []change{{From: part, To: "mia.txt", Note: &note{By: "Mia", Ver: "u" + hers, Size: 3}}, {From: "Raj/x.txt", To: "Raj/y.txt"}} {
		if _, err := d.s.notes.begin(c); err != nil {
			t.Fatal(err)
		}
	}
	if err := renameFree(d.s.root, "Raj/x.txt", stopover("Raj/x.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(d.dir, part)); err != nil { // her computer has given it up
		t.Fatal(err)
	}
	d.crash()
	d.start()
	if e := d.stat("/Raj/x.txt"); !e.Added || wire.UploadOf(e.Ver) != his {
		t.Errorf("it is %+v", e)
	}
	d.same("Raj/x.txt", "raj's work")
}

// What came after the last note is lost when the program is killed, and can
// come back different. Then it needs another name, because other computers
// remember parts of files by their version.
func TestOneVersionOneContent(t *testing.T) {
	const id = "aaaaaaaaaaaaaaaaaaaa"
	d := newDisk(t)
	d.must("", "POST", "/v1/new?size=20&id="+id+"&p=/film.mov", nil, nil)
	d.must("", "PUT", "/v1/new/"+id+"?at=0", []byte("0123456789"), nil)
	d.restart()
	seen := map[string]bool{}
	for _, text := range []string{"the first!", "the second", "the third!"} {
		d.must("", "PUT", "/v1/new/"+id+"?at=10", []byte(text), nil)
		ver := d.stat("/film.mov").Ver
		if seen[ver] {
			t.Fatalf("%q is version %s, and so was something else", text, ver)
		}
		seen[ver] = true
		d.crash()
		d.start()
	}
}

// Somebody asks for the second time to delete a file, because the first answer
// did not come, and the box is switched off. No answer is right, "done" is not.
func TestNoAnswerWhileStopping(t *testing.T) {
	const id = "aaaaaaaaaaaaaaaaaaaa"
	d := newDisk(t)
	if code := d.upload(id, "/a.txt", "raj", ""); code != "" {
		t.Fatal(code)
	}
	d.s.turn.Lock() // the disk is slow with somebody else's change
	remove := func(ctx context.Context) error {
		_, _, err := d.ask(ctx, "POST", "/v1/remove?p=/a.txt&v=*"+id, wire.HeaderOnce, "the same name")
		return err
	}
	ctx, stop := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer stop()
	remove(ctx)
	second := make(chan error)
	go func() { second <- remove(t.Context()) }()
	time.Sleep(100 * time.Millisecond)
	d.s.stop()
	time.Sleep(50 * time.Millisecond)
	d.s.turn.Unlock()
	if err := <-second; err == nil {
		if _, err := os.Stat(filepath.Join(d.dir, "a.txt")); err == nil {
			t.Error("it was told that the file is deleted, and it is there")
		}
	}
}
