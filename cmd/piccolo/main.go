//go:build windows

// Piccolo Drive shows a team's disks in File Explorer, in one drive with a
// folder for each. The one program installs itself, asks for a link, and then
// stays next to the clock.
package main

import (
	"context"
	"log"
	"os"
	"path"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/core/link"
	"github.com/AtDexters-Lab/piccolo-drive/core/small"
	"github.com/AtDexters-Lab/piccolo-drive/core/wire"
	"github.com/AtDexters-Lab/piccolo-drive/internal/win"
	"github.com/AtDexters-Lab/piccolo-drive/internal/winfs"
	"github.com/AtDexters-Lab/piccolo-drive/internal/words"
)

// app is what happens on the thread that talks to Windows. Everything in it is
// only touched there.
type app struct {
	set   settings
	shelf *link.Shelf
	drive *drive // nil while there is no disk, or after somebody ejected it
	disks []*disk
	tray  *win.Tray
	card  *win.Card
	try   int   // counts the attempts to connect
	first *disk // it was connected by hand and is about to be there
	last  map[string]time.Time
}

func main() {
	mode, given := "", ""
	for _, x := range os.Args[1:] {
		if strings.HasPrefix(x, "-") {
			mode = x
		} else {
			given = x
		}
	}
	closeLog := logTo(mode)
	defer closeLog()
	defer func() {
		if r := recover(); r != nil {
			log.Printf("the app ended by a mistake: %v\n%s", r, debug.Stack())
			panic(r)
		}
	}()
	switch mode {
	case "-install", "-remove":
		do := install
		if mode == "-remove" {
			do = remove
		}
		if err := do(); err != nil {
			log.Printf("%s: %v", mode, err)
			closeLog()
			os.Exit(2)
		}
		return
	case "-uninstall":
		uninstall(closeLog)
		return
	}
	if !complete() {
		setup(given)
		return
	}
	if !strings.EqualFold(program(), installedAt()) {
		again(given)
		return
	}
	a := &app{set: readSettings(), shelf: &link.Shelf{}, last: map[string]time.Time{}}
	if !win.Start("PiccoloDrive", given, a.heard, a.ending) {
		return
	}
	perUser()
	a.tray = win.NewTray(1, product, a.open, a.menu)
	defer a.tray.Remove()
	for _, s := range a.set.Disks {
		l, err := unprotect(s.Link)
		if err != nil {
			log.Printf("the link of %s: %v", s.Name, err)
			continue
		}
		a.begin(s, l)
	}
	if len(a.disks) > 0 {
		a.show()
	}
	a.look()
	if given != "" || len(a.disks) == 0 && mode != "-quiet" {
		a.connect(given)
	}
	win.Loop()
	a.ending()
}

// heard gets what a second start of the app was given.
func (a *app) heard(given string) {
	switch {
	case given == "leave":
		a.quit()
	case given != "":
		a.connect(given)
	case a.card != nil:
		a.card.Show()
	default:
		a.open()
	}
}

func (a *app) ending() {
	if a.drive != nil {
		d := a.drive
		a.drive = nil
		d.end()
	}
	var all sync.WaitGroup
	for _, x := range a.disks {
		all.Go(x.end)
	}
	all.Wait()
	a.disks = nil
}

func (a *app) quit() { a.ending(); win.Quit() }

// begin uses a disk. It gets its folder at once.
func (a *app) begin(s saved, l string) *disk {
	x := &disk{id: s.ID, link: l, name: a.set.Name, device: a.set.Device, place: a.shelf.Add(s.Name), films: !a.set.NoProxies}
	x.state.Name = s.Name
	x.news = func() { win.Do(func() { a.changed(x) }) }
	x.told = func(e link.Event) { win.Do(func() { a.event(x, e) }) }
	a.disks = append(a.disks, x)
	x.start()
	return x
}

// drop stops using a disk, and then does something else.
func (a *app) drop(x *disk, then func()) {
	a.disks = slices.DeleteFunc(a.disks, func(y *disk) bool { return y == x })
	go func() {
		x.end()
		x.place.Remove()
		if x.unwanted {
			x.forget()
		}
		win.Do(then)
	}()
}

// show makes the drive appear.
func (a *app) show() error {
	if a.drive != nil {
		return nil
	}
	d, err := mount(a.shelf, a.set.Letter, winfs.Options{
		Refused: func(why winfs.Why, p string) { win.Do(func() { a.refused(why, p) }) },
		Opened:  a.opened(),
	})
	if err != nil {
		log.Printf("showing the drive: %v", err)
		return err
	}
	a.drive = d
	go func() {
		<-d.Ended()
		win.Do(func() {
			if a.drive == d { // somebody ejected it
				a.drive = nil
				showIcon(d.letter, false)
				a.look()
			}
		})
	}()
	return nil
}

func (a *app) save() {
	a.set.Disks = nil
	for _, x := range a.disks {
		l, err := protect(x.link)
		if err != nil {
			log.Printf("keeping a link: %v", err)
			continue
		}
		a.set.Disks = append(a.set.Disks, saved{x.id, x.place.Name(), l})
	}
	if err := a.set.write(); err != nil {
		log.Printf("keeping the settings: %v", err)
	}
}

// open is what a click on the icon does.
func (a *app) open() {
	if len(a.disks) == 0 {
		a.connect("")
		return
	}
	if len(a.disks) == 1 {
		a.openAt(a.disks[0].place.Path("/"))
		return
	}
	a.openAt("/")
}

func (a *app) openAt(p string) {
	if a.show() != nil {
		return
	}
	where := a.drive.path(p)
	go func() { // it can take a moment if the box does not answer
		if err := win.Open(where); err != nil {
			log.Printf("opening %s: %v", where, err)
		}
	}()
}

func (a *app) menu() (all []win.Item) {
	add := func(x ...win.Item) { all = append(all, x...) }
	if len(a.disks) > 1 {
		add(win.Item{Text: "Open " + a.driveName(), Do: a.open, Main: true}, win.Item{})
	}
	for _, x := range a.disks {
		s := x.status()
		folder := func() { a.openAt(x.place.Path("/")) }
		if len(a.disks) == 1 {
			add(win.Item{Text: "Open " + s.Name, Do: folder, Main: true})
		} else {
			add(win.Item{Text: s.Name, Do: folder})
		}
		add(win.Item{Text: s.Line()})
		for _, p := range []string{s.Proxies(), s.Extra()} {
			if p != "" {
				add(win.Item{Text: p})
			}
		}
		if line, which := s.NoProxies(); line != "" {
			add(win.Item{Text: line + "…", Do: func() {
				win.Ask(product, line, which, "Close", "")
				x.seen(s.Small.Not)
			}})
		}
	}
	if len(a.disks) == 0 {
		return append(all, win.Item{Text: "Connect to a disk…", Do: func() { a.connect("") }, Main: true}, win.Item{}, win.Item{Text: "About", Do: about}, win.Item{Text: "Quit", Do: a.quit})
	}
	add(win.Item{}, win.Item{Text: "Connect another disk…", Do: func() { a.connect("") }})
	for _, x := range a.disks {
		add(win.Item{Text: "Disconnect " + x.place.Name() + "…", Do: func() { a.disconnect(x) }})
	}
	add(win.Item{Text: "Make proxies of films", Tick: !a.set.NoProxies, Do: a.switchProxies})
	on := atLogin()
	add(win.Item{Text: "Start with Windows", Tick: on, Do: func() { setAtLogin(!on) }}, win.Item{}, win.Item{Text: "About", Do: about}, win.Item{Text: "Quit", Do: a.askQuit})
	return all
}

func (a *app) switchProxies() {
	a.set.NoProxies = !a.set.NoProxies
	a.save()
	for _, x := range a.disks {
		x.proxies(!a.set.NoProxies)
	}
}

// about names the driver in the words its licence asks for.
func about() {
	const text = "Open source, under the AGPL-3.0:\nhttps://github.com/AtDexters-Lab/piccolo-drive\n\n" +
		"The drive in File Explorer is made with:\nWinFsp - Windows File System Proxy, Copyright (C) Bill Zissimopoulos\nhttps://github.com/winfsp/winfsp\n\n" +
		"Proxies are made with:\nFFmpeg and x264\nhttps://ffmpeg.org, https://www.videolan.org/developers/x264.html"
	if win.Ask(product, product+" "+version, text, "Licences", "Close") {
		win.Open(licencesAt())
	}
}

func (a *app) driveName() string {
	if a.drive == nil {
		return "Piccolo"
	}
	return "Piccolo (" + a.drive.letter + ")"
}

// look brings the icon up to date.
func (a *app) look() {
	if len(a.disks) == 0 {
		a.tray.Set(1, product)
		return
	}
	icon, lines := 2, []string(nil)
	for _, x := range a.disks {
		s := x.status()
		if s.Ready && s.Live && icon == 2 {
			icon = 1
		}
		if s.Ready && s.Live && s.Files > s.Held {
			icon = 3
		}
		if len(a.disks) == 1 {
			lines = append(lines, s.Name, s.Line())
			if s.Small.Ready < s.Small.All {
				lines = append(lines, s.Proxies())
			}
		} else {
			lines = append(lines, words.Short(s.Name, 24)+": "+s.Line())
		}
	}
	a.tray.Set(icon, strings.Join(lines, "\n"))
}

func (a *app) changed(x *disk) {
	if !slices.Contains(a.disks, x) {
		return
	}
	a.look()
	if a.first != x {
		return
	}
	s := x.status()
	switch {
	case s.Ready:
		a.first = nil
		a.save()
		setAtLogin(true)
		if a.card != nil {
			a.card.Close()
			a.card = nil
		}
		folder := func() { a.openAt(x.place.Path("/")) }
		folder()
		more := "What you save there is sent to the disk by itself."
		if a.shelf.ReadOnly(x.place.Path("/")) {
			more = "You can open and copy its files."
		}
		a.tray.Say(s.Name+" is ready", "It is in File Explorer, on drive "+a.drive.letter+"\n"+more, folder)
	case s.Err != nil:
		a.first = nil
		a.drop(x, func() { a.failed(s.Err) })
	}
}

func (a *app) failed(err error) {
	a.look()
	if len(a.disks) == 0 && a.drive != nil {
		d := a.drive
		a.drive = nil
		d.end()
	}
	if a.card != nil {
		a.card.Trouble(words.Excuse(err))
	}
}

// connect opens the card where somebody puts in a link. If the disk behind it is
// here already, they want its folder, unless we have given up on it: then it is
// connected again.
func (a *app) connect(given string) {
	l := words.Link(given)
	if i := slices.IndexFunc(a.disks, func(x *disk) bool { return x.link == l && !words.Hopeless(x.status().Err) }); i >= 0 {
		a.openAt(a.disks[i].place.Path("/"))
		return
	}
	if l == "" {
		l = words.Link(win.Clipboard())
		if slices.ContainsFunc(a.disks, func(x *disk) bool { return x.link == l }) {
			l = ""
		}
	}
	p := win.Page{
		Heading: "Connect to a disk",
		Text:    "It shows up in File Explorer like a normal drive.",
		Fields:  []win.Field{{Label: "Link", Value: l, Hint: "The one you were sent. It starts with https://"}},
		Button:  "Connect",
		Do:      a.tryLink,
	}
	if len(a.disks) == 0 || a.set.Name == "" {
		p.Fields = append(p.Fields, win.Field{Label: "Your name", Value: a.set.Name, Hint: "The others see it next to the files you add."})
	}
	if len(a.disks) > 0 {
		p.Heading, p.Text = "Connect another disk", "It gets its own folder in "+a.driveName()+"."
	}
	if a.card != nil {
		if a.first == nil {
			a.card.Turn(p)
		}
		a.card.Show()
		return
	}
	a.card = win.NewCard(product, p, func() { a.card = nil; a.try++ })
}

func (a *app) tryLink(v []string) {
	name := a.set.Name
	if len(v) > 1 {
		name = strings.TrimSpace(v[1])
	}
	l := words.Link(v[0])
	if _, err := link.Dial(l, name, a.set.Device); err != nil {
		a.card.Trouble(words.Excuse(link.ErrLink))
		return
	}
	a.card.Busy("Connecting…", "Looking for the disk…")
	a.set.Name = name
	a.try++
	try, device := a.try, a.set.Device
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		h, err := link.Ask(ctx, l, name, device)
		if err != nil {
			log.Printf("asking for the disk: %v", words.Hide(err))
		}
		win.Do(func() {
			if a.try == try {
				a.found(h, l, err)
			}
		})
	}()
}

func (a *app) found(h wire.Hello, l string, err error) {
	if err != nil {
		a.card.Trouble(words.Excuse(err))
		return
	}
	if a.set.Name == "" && !h.ReadOnly {
		a.card.Trouble("Type your name, so the others know whose files these are.")
		return
	}
	use := func() {
		x := a.begin(saved{ID: h.DiskID, Name: h.Disk}, l)
		a.first = x
		if a.show() != nil {
			a.first = nil
			a.drop(x, func() {
				a.look()
				if a.card != nil {
					a.card.Trouble("The drive could not be shown. Restart this computer and try again.")
				}
			})
		}
	}
	for _, x := range a.disks {
		if x.id == h.DiskID { // the same disk with a new link
			a.drop(x, use)
			return
		}
	}
	use()
}

func (a *app) disconnect(x *disk) {
	s := x.status()
	text := "Its folder disappears from File Explorer. Everything on the disk stays where it is."
	if s.Files > 0 {
		text = words.Unsent(s.Files) + ". What is missing stays on this computer, and is sent when you connect to this disk again."
	}
	if !win.Ask(product, "Disconnect "+s.Name+"?", text, "Disconnect", "Cancel") || !slices.Contains(a.disks, x) {
		return
	}
	x.unwanted = true
	a.drop(x, func() {
		if len(a.disks) == 0 && a.drive != nil {
			d := a.drive
			a.drive = nil
			d.end()
		}
		a.save()
		a.look()
	})
}

func (a *app) askQuit() {
	n := 0
	for _, x := range a.disks {
		n += x.status().Files
	}
	if n > 0 && !win.Ask(product, words.Unsent(n),
		"What is missing stays on this computer until Piccolo Drive runs again. Until then the others do not have it.", "Quit anyway", "Keep running") {
		return
	}
	a.quit()
}

// event tells about something somebody else did to a file from here.
func (a *app) event(x *disk, e link.Event) {
	if a.drive == nil {
		return
	}
	at := x.place.Path(e.Path)
	name := words.Short(path.Base(at), 40)
	folder := func() { a.openAt(path.Dir(at)) }
	if e.Kind == link.Deleted {
		a.tray.Say("“"+name+"” was deleted", "Somebody deleted it before all of it was sent.", folder)
		return
	}
	go func() {
		who := "Somebody else"
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		for ctx.Err() == nil { // the list with the name is on its way
			if i, err := a.shelf.Stat(ctx, at); err == nil && i.By != "" {
				who = i.By
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		win.Do(func() {
			a.tray.Say("“"+name+"” has two versions", who+" has saved it too. Yours is right next to it: “"+words.Short(path.Base(e.To), 60)+"”.", folder)
		})
	}()
}

// refused explains why Windows says that somebody needs permission.
func (a *app) refused(why winfs.Why, p string) {
	disk, rest, _ := strings.Cut(strings.TrimPrefix(p, "/"), "/")
	looks := why == winfs.OnlyLook || rest != "" && a.shelf.ReadOnly(p)
	if looks {
		p = "/" + disk // it is the same for all that is on it
	}
	lately := func(x string) bool { return time.Since(a.last[x]) < 8*time.Second }
	if len(a.disks) == 0 || lately(p) {
		return
	}
	for x := range a.last {
		if path.Dir(x) == p && lately(x) {
			return // it is about something in this folder
		}
	}
	if len(a.last) > 200 {
		clear(a.last)
	}
	a.last[p] = time.Now()
	name := "“" + words.Short(path.Base(p), 40) + "”"
	switch {
	case why == winfs.OnlyDisks:
		a.tray.Say("Open a disk first", "This drive only holds the folders of the disks. Put your files into one of them, for example “"+a.disks[0].place.Name()+"”.", nil)
	case looks:
		a.tray.Say("Nothing can be changed on “"+words.Short(disk, 32)+"”", "With this link you can open and copy the files, but not add, change or delete anything.", nil)
	case rest == "":
		a.tray.Say(name+" is a whole disk", "It cannot be deleted or renamed here. To take it out of this drive, click the Piccolo icon next to the clock with the right mouse button.", nil)
	default:
		a.tray.Say(name+" cannot be changed", "It is one of the original files on "+disk+". You can open and copy them, but not delete or rename them.", nil)
	}
}

// opened returns what looks out for somebody who waits for films in DaVinci Resolve
// although they have proxies. Resolve does not use them in a new project, until
// somebody tells it to.
func (a *app) opened() func(program string, id int, i link.Info) winfs.Reader {
	h := small.NewHint(func(string) {
		log.Printf("Resolve is not using the proxies")
		win.Do(func() {
			a.tray.Say("Resolve is not using the proxies", "They are ready and play more smoothly. In Resolve, choose Playback > Proxy Handling > Prefer Proxies.", nil)
		})
	})
	return func(program string, id int, i link.Info) winfs.Reader {
		if strings.EqualFold(program, "Resolve.exe") {
			if l := h.Open(id, i.Path, i.Size); l != nil {
				return l
			}
		}
		return nil
	}
}

// setup is what the program does when it was only downloaded so far.
func setup(given string) {
	done := false
	if !win.Start("PiccoloDriveSetup", "", func(string) {}, func() {}) {
		return
	}
	var card *win.Card
	p := win.Page{
		Heading: "Install Piccolo Drive",
		Text:    "It shows your team's disks in File Explorer, like drives of this computer. Windows asks for your permission once.",
		Button:  "Install",
		Shield:  true,
	}
	doing := "Installing…"
	if _, err := os.Stat(installedAt()); err == nil {
		p.Heading, p.Button, doing = "Update Piccolo Drive", "Update", "Updating…"
		p.Text = "Close your editing programs first, because the disks are away for a few seconds. Windows asks for your permission once."
	}
	p.Do = func([]string) {
		card.Busy(doing, "This takes a few seconds.")
		go func() {
			leave()
			code, err := win.RunAsAdministrator(program(), "-install")
			win.Do(func() {
				switch {
				case win.Cancelled(err):
					card.Trouble("Nothing has changed, because Windows did not get your permission.")
				case err != nil || code != 0 || !complete():
					log.Printf("installing: %v, code %d", err, code)
					card.Trouble("Installing did not work. Restart this computer and try again.")
				default:
					done = true
					card.Close()
					win.Quit()
				}
			})
		}()
	}
	card = win.NewCard(product, p, win.Quit)
	win.Loop()
	if done {
		again(given)
	}
}

// leave ends the app that is running, and waits for that.
func leave() {
	for range 40 {
		if !win.Tell("PiccoloDrive", "leave") {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// unsent counts the files that are only on this computer so far. disk is "*"
// for all disks.
func unsent(disk string) int {
	files := map[string]bool{}
	for _, kind := range []string{"json", "now"} {
		all, _ := filepath.Glob(filepath.Join(home(), "disks", disk, "sending", "*."+kind))
		for _, x := range all {
			file, _, _ := strings.Cut(filepath.Base(x), ".")
			files[filepath.Join(filepath.Dir(x), file)] = true
		}
	}
	return len(files)
}

func uninstall(closeLog func()) {
	if !win.Start("PiccoloDriveSetup", "", func(string) {}, func() {}) {
		return
	}
	text := "The drive disappears from File Explorer. Everything on the disks stays where it is."
	if n := unsent("*"); n > 0 {
		text = words.Files(n) + " may not have been sent yet. Uninstalling deletes what is only on this computer."
	}
	if !win.Ask(product, "Uninstall Piccolo Drive?", text, "Uninstall", "Cancel") {
		return
	}
	leave()
	code, err := win.RunAsAdministrator(program(), "-remove")
	if err != nil || code != 0 {
		log.Printf("removing: %v, code %d", err, code)
		if !win.Cancelled(err) {
			win.Ask(product, "Uninstalling did not work", "Restart this computer and try again.", "Close", "")
		}
		return
	}
	closeLog() // or it could not be deleted
	forget()
}
