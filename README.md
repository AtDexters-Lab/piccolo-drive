# Piccolo Drive

A small box shares a hard disk with a team, wherever they are. On Windows the disk shows up as a
drive in File Explorer, with one folder per disk, and everywhere else in a browser.

![Stage: Alpha](https://img.shields.io/badge/Stage-Alpha-orange)

Files open while they are still being fetched, and a file somebody saves can be opened by the
others before it has been sent completely. Of big films the Windows app makes proxies, small
copies that DaVinci Resolve finds by itself, so that a team can edit over ordinary lines. The box
shares the disk, so nobody's computer has to stay on. The files go straight from the box to the
visitor wherever their networks allow it. Elsewhere they go through a relay, encrypted on the
whole way.

**It is young.** It runs in Windows 11 and on one kind of box so far, nobody outside has checked
its security, and it has [known limits](#known-limits). Do not let it be the only place where
your files are.

## The app for Windows

[Download it](https://github.com/AtDexters-Lab/piccolo-drive/releases/latest/download/PiccoloDrive.zip),
open the file, then "Piccolo Drive" in it. It is not signed yet, so Windows asks: choose "More
info", then "Run anyway". The first time it needs an administrator, for the driver, and then
the link of a disk. Where Windows 11 has
[Smart App Control](https://support.microsoft.com/en-us/topic/what-is-smart-app-control-285ea03d-fa88-4d56-882e-6698afdb7003)
switched on, it refuses the app.

GitHub builds the download from the source here (`.github/workflows/release.yml`). `./build.sh`
with the same version of Go makes the same program, byte for byte.

## Parts

`core/` is written once, in Go, for all our programs and every system: what the two sides say
to each other, how they find each other, the straight line, reading ahead, saving, versions.
Outside of it is what every system does in its own way: how a disk shows up (File Explorer,
Finder, Files on a phone), the icon, the installer, and what an app may do in the background.

| Where | What |
|---|---|
| `core/wire` | what the two sides say to each other |
| `core/link` | a visitor's engine: folders, reading ahead, files on their way out |
| `core/direct` | the straight line to the box, past the relays: the box's end, and an app's |
| `core/share` | the disk's side: listing, reading, saving, versions |
| `core/share/page` | what a browser gets: the disk as a file explorer, and its end of the straight line |
| `core/films` | which files are films, and which film a small copy ("proxy") shows |
| `core/small` | small copies of films ("proxies") for editing programs and browsers |
| `core/remote` | the disk's way in from the internet, through [Namek](https://github.com/AtDexters-Lab/namek-server) and [our relays](https://github.com/AtDexters-Lab/nexus-proxy), and its certificate |
| `cmd/piccolo-share`, `box/` | the program on the box, next to the disk, and how it starts |
| `cmd/piccolo`, `internal/win`, `internal/words` | the Windows app: installer, icon, small windows, texts |
| `internal/winfs` | the drive in Windows, on [WinFsp - Windows File System Proxy, Copyright (C) Bill Zissimopoulos](https://github.com/winfsp/winfsp) |
| `cmd/driveprobe`, `cmd/slowline`, `internal/slowline`, `internal/standin`, `tools/` | measuring, slow lines, stand-ins for tests |

`build.sh` also checks that the core builds for Windows, Mac, Android and iPhone. It has
only run on Linux and Windows so far. `core/remote` does not build for Windows, because of
one file in Namek's library (`tpmdevice`). It is needed there once a laptop speaks for its own
disk, which is planned.

## Build and try

`./build.sh` builds all of it into `out`, or into the folder you name. The app is
one file, `Piccolo Drive.exe`. The number in `cmd/piccolo/version.txt` has to
grow for an update to be offered. `PiccoloDrive.zip` is the same file for people to download:
it is not signed, and Edge hides such a program behind two menus when it comes alone. In a
ZIP file it comes through Edge and Chrome, and only Windows itself asks once.

`ffmpeg.exe` and `winfsp.msi` are in the source as they are, so nothing but Go is needed.

For a new version write its number into `version.txt`, run `./build.sh` (it also renews two
files that belong to the source, the resources and the licences in `cmd/piccolo`), and push a
tag such as `v0.4.1`. GitHub does the rest.

To try it, share any folder: `out/linux/piccolo-share -dir FOLDER -new -name "A disk"` gives
it its keys, once, and `out/linux/piccolo-share -dir FOLDER` shares it and prints its link,
which goes into the app's window or a browser. `out/linux/slowline -listen ADDRESS:7444 -to
ADDRESS:7443 -down 50 -up 50 -delay 15ms` puts a slow line in front of it.

## On the box

Any small Linux computer with systemd should do. It has only run on one, "the TV box": an
Android TV box (MXQ Pro, Allwinner H3, 1 GB of memory, Wi-Fi) with Armbian. All dates here are
from December 2026.

`box/set-up.sh`, with `piccolo-share` for the box beside it, makes a box share any Btrfs
disk with the label `piccolo` that is plugged in. `box/set-up.sh NAME` also gives the disk
that is there now its keys and its name, once in its life. systemd mounts the disk at `/disk`,
starts the program after that and stops it when the disk goes. The link is in
`/run/piccolo/link`, for root only. Tried on the TV box on Dec 25: cable gone and back
(by software, away for 0.05 to 3 seconds), answering again 3 seconds after the disk is
back; box reset without warning in the middle of saving, answering after 40 seconds, all
64 confirmed files there and right; box restarted, reachable from outside after 51 seconds.

**The box has nothing of its own.** All that makes a disk itself is on the disk, in
`.piccolo/keys.json`: its name, its link, its certificate and its keys for the internet.
Plugged into another box it has the same link, and the first box can go to somebody else.
Only the box's Wi-Fi password is on the box. A disk gets keys only with `set-up.sh NAME`:
with new ones nobody's old link would work, so without a usable `keys.json` the program
stops and says why.

`tools/truth.py DEV` tells whether a disk really saves what it says it saved. It writes
over the disk, so only use it on an empty one. `tools/pace.py` measures the program on it.

## From anywhere

With `-anywhere` the disk registers with Namek as [piccolod](https://github.com/AtDexters-Lab/piccolod)
does (same library, same requests), gets a name like `<20 characters>.piccolospace.com`, and keeps a line open to each
of our relays. A visitor's connection stays encrypted from their computer to the disk; a
relay sees the name and nothing else. `-namek URL` uses a Namek of your own, and Namek says
which relays there are. Off again: take `-anywhere` out of the service.

Measured on Dec 25 through our two relays, box and visitor both at home behind the same
line: mostly 10 to 17 Mbit/s reading, 22 saving, 80 ms for a small question alone and about half
a second beside a big transfer. With a relay in the same room and the same 50 ms of delay
the box does 42 to 45. Both relays together give no more than one, so the rest is lost on
the way between that line and the relays' data centre. Not measured: a visitor elsewhere.
Asked with a new connection every 2 seconds for 11 minutes, over two renewals of the
sign-in at the relays, the disk answered 286 of 286 times (0.3 s each, the worst 1.2 s).
`90-piccolo-net.conf` matters here: it more than doubles the speed on a line that loses
one packet in 2,000. Which setting the relays use towards visitors is not checked.

- The disk has a certificate from Let's Encrypt for its name, so browsers open the link
  without a warning. The box asks for it, proves the name through Namek, keeps it in
  `.piccolo/certificate.json` and renews it after two thirds of its life.
- After `#` the link names the disk's key, and our app accepts nobody else. That holds
  through every renewal. A browser never sends this part.
- Namek wants a TPM. It asks one for two things: to open something sealed for it, and
  to sign a number. `core/remote/keys.go` does both with two keys from `keys.json`, and
  answers like the software TPM piccolod uses (a test compares them). Namek counts both
  as "unverified". So the box needs no other program for this.
- Whoever has had the disk in their hands can have copied the keys, and could later pose as
  it. They have seen all the files anyway. The remedy is new keys, which means a new link.
- While Namek is away, lines that are open last 10 to 16 minutes, and one that drops
  comes back only with Namek. In the disk's own network nothing changes.
- `-visitors` lets the box's log name everybody who comes: the name they gave, a short mark
  for their computer, and their address. That is personal data, so it is off by itself.
- Namek's library does not compile for Windows (`pkg/tpmdevice` and `pkg/swtpm` need a
  build tag each). The app needs that once it speaks for a disk on the laptop itself.

## In a browser

The link opens the disk as a file explorer, on phones too: folders, search, films that
play at once, adding files, who else is here. The key is in the address, there are no
cookies, and nothing on the page comes from anywhere else.
With `piccolo-share -first FILE` somebody new sees that film before anything else, and is
asked for a name only on the way to the folders.

One line tells those who get a link what it was shared with: "Shared from Raj's disk with Piccolo
Drive Pro" (`.about` in `page/page.html`). It stands beside the button that opens the disk, and with
a link for looking (below) also under the files. Whoever has given a name works on the disk and does
not see it. It leads to our website, which does not learn where somebody comes from, only
`utm_source=shared`, or `demo` from a public disk.

On a Windows computer "Open in File Explorer" starts our app with the link. With
`piccolo-share -app URL` the page also offers the app: when nothing has opened after 2.5
seconds, it shows how to install it. The link is in the clipboard by then, where the app
looks when it starts for the first time, so nobody has to type it.

Films play from **looks**: small copies in `.piccolo/looks`, one folder for each version of
a file (`look.json` says what is in it: `t.jpg` picture, `s.jpg` strip, `p.jpg` large
picture, `b-01.jpg` pages, `v.mp4` film, `a.mp3` sound). `.piccolo/looks/card.jpg` is the
picture WhatsApp shows. Nothing makes looks by itself yet. Without them a browser plays what it can
play itself, or a file with the same name in a `Proxy` folder beside it. A film somebody
adds gets its picture and strip from the browser that adds it.

## A link for looking

With `-readonly` people can open, play and copy everything, and change nothing. Nobody needs to give
a name, and nobody sees who else is there or how full the disk is. Our app shows such a disk in File
Explorer from version 0.6 on. Do not give the link to people with an older one: that takes what they
save there, and can never send it.

`-public` is for such a link that everybody can have, on a website for example
(`core/share/public.go`):

- All visitors together get 20 Mbit/s, and whoever has had least comes next. With `-behind FILE`,
  the `cpu.stat` of another service, they get only 3 while that one is at work.
- While 8 of them are reading, too little is left for the relays (see below), or that service is at
  work, whoever opens the page gets one that says so. A website can ask before it shows the link:
  `GET /d/KEY/open` answers `{"open":true}`, or `false` with `"why":"full"` or `"busy"`.
- With an empty file `.piccolo/closed` in the folder the answer is `false` with `"closed"`, and the
  link itself works all the same. So you can try it before others see it, or take it off a website
  without touching that.
- Whoever is inside is not refused anything because of all this, unless they load the page again. It
  only takes longer.
- Films of more than 200 MB play, but browsers cannot download them.
- Traffic through our relays costs money. All visitors together can get 5 GB that way at once and
  5 GB a day after that, and one of them 1 GB and 500 MB. Whoever has used that up gets so little
  that films stop and our app reports an error, until the next day.
- How a film went in a browser without a worker (see below) is a line in the log: `plays`, or why
  not. We cannot try all those browsers. It does not say who the visitor was.
- Straight to the box there is only the usual way (see below). Many ports at a time would fill the
  tables of the routers there, and people who work on the disk need those. So visitors behind two
  routers, or whose provider changes ports, come through a relay.

To have both, a link for work and one for looking, let the program run twice, each time with a
folder of its own: it keeps its keys and its address in there.

## Straight to the box

The relays cost money for every byte, so they only bring the page, introduce the two to each
other and fill the time until the line is open. Everything else goes straight from the box to
the visitor and back (WebRTC), wherever their networks allow it, for browsers and for our app. The page says which way it
is: "direct" or "through the relay". The app writes it into its log. What is under way moves
over when the line opens late, and back when it breaks.

- `end.go` is what both ends have in common, `host.go` the box, `visit.go` and `keep.go` our
  app, `page/direct.js` a browser.
- `page/load.js` brings all that the page shows, plays or saves. Whoever adds something to the
  page asks it for the content and need not think about how that gets there. There is one rule for
  it, `way` in `page/direct.js`: over the line as soon as it is open. What is asked for before that
  comes through the relay at once, about 2 MB on one visit. After those it waits for the line, at
  most 2.5 seconds and only while the first try is under way or the line has just broken, and then
  the relay goes on.
- Where the browser has our service worker (`page/sw.js`), an ordinary address is enough: the
  worker gives films, pictures and downloads their content by that rule, a piece at a time. Without
  one the page brings it itself. A download takes the line if that is open when it begins. In
  Safari the worker does not hear of downloads. There the page collects a file of up to 250 MB
  (100 on a phone) and then hands it over; a larger one goes through the relay.
- On an iPhone, a browser inside another app, such as Instagram's, has no service workers. There
  `page/pieces.js` hands a film to the player: a small one as a whole, a longer one in pieces of a
  second or more, cut from the MP4 or QuickTime file as it lies on the disk (H.264 and AAC; from
  iOS 17.1 on). Inside an app the relay brings only the beginning, those 2 MB, or 25 MB on a
  public link, which is most of a minute of a small copy, and no downloads. Without a line the
  film runs to the end of that, and then the page says "Open in Safari to play". It says so too
  when it sees that a film does not really run. Other browsers without a worker try the same and
  take the relay after that. Tried with WebKit on Linux and Chromium; on real iPhones we know only
  from visits to our public disk that films start.
- The box waits at three ports ("doors"), because home routers and providers want opposite
  things. `waiting` opens the home's own routers with packets that end before the provider
  (it counts the routers) and lets the visitor speak first. `first` speaks at once, `second`
  right after the visitor. A fourth is for IPv6 and preferred over all. It needs IPv6 at the
  disk's home and a relay that answers at port 3478 over IPv6, because browsers keep their
  own IPv6 address to themselves until then.
- Where the internet sees it, the box learns from our relays at port 3478. That port
  matters: with others, Airtel's equipment lets nobody in.
- **Many ports** (`many.go`). Some providers and company networks give every conversation
  another port, so nobody can tell the box which one to open. If nothing has worked after
  1.5 to 2 seconds, the box opens 4,000 ports for the visitor's address from a new door, and
  the visitor knocks from many ports at once: our app from 64, up to five times, a browser
  from 24, up to three times. If the box's own provider does that, our app and the box change
  parts. Only when both networks are like that nobody finds a way, and the relay is left.
- Two of a browser's many lines can open in the same moment. The browser says which one it
  takes, and then the box ends the others. If the box guessed, it could end the wrong one.
- Always a new door for that. When 64 ports of an address have knocked at a door in vain (24
  do no harm), something on the line of our test home refuses what is opened from the same
  door for that address, until half a minute after the last knock. Which device does it is
  not known.
- Pion makes the connection. We encrypt the packets ourselves with the keys of its
  handshake, and choose ChaCha20 where the browser has it: 28.7 instead of 12 to 19 Mbit/s
  from the TV box.
- Whoever gets the straight line has shown the key of the link first, through the relay.
- When the line breaks, programs wait 3 seconds at most, also in the middle of a big save,
  and go on through the relay. Both ends say goodbye, so nobody waits for one who has left.
- 100 visitors at once have room on straight lines, and 100 more may be on their way in. The
  lines of browsers that try many ports count apart, so they cannot shut anybody else out.

What it reaches, in a simulated internet with the real code: from a home behind two
routers and Airtel all 10 kinds of visitor network and two more, with our app and with
browsers. From a home whose provider gives every conversation another port, our app
reaches it from all but three of them, a browser only from three.

Real browsers behind real Linux routers (`iptables` in networks of their own): Chromium and
WebKit came straight behind a router with a random port out of 64,000 for every conversation,
70 of 70, most after 4 seconds, the slowest after 11, and behind an ordinary one after 0.4.
A colleague from the same office who comes while the ports are open: 10 of 10, after 3.4.

Measured on the TV box in our test home:

| | at home | as from another Airtel home |
|---|---|---|
| our app: straight after | 0.2 to 0.8 s | 2.1 to 5.1 s, 12 of 12 in a row |
| Chromium, WebKit: straight after | 0.8 to 1.1 s | 3.4 to 11 s, 12 of 12 in a row |
| reading with our app | 28 to 35 Mbit/s | 11 to 15 Mbit/s |
| adding files in a browser | 27 to 30 Mbit/s | |
| downloading in a browser while the film plays | 19 and 12, together 30 | |
| the film plays after | 0.4 to 0.5 s | 0.5 to 1.9 s |

Edge in Windows, at home: the film plays after 0.4 to 0.7 s, and 60 jumps in it took 0.4 on
average and never more than 0.95. While its window is covered by another one, Edge does not
start a film; it plays as soon as the window can be seen.

"As from another home" is this home's own line: Airtel sends packets for one of its own
addresses back in. Before the straight line is there, films play through the relay. The
home's other connections did not notice 6,000 open ports (new ones all answered, no ping
lost). A phone on mobile data came straight in 0.3 seconds on Dec 26. Not tried: a really
different home or company network, and an IPv6 line.

## Proxies

Nobody can edit a film of 500 Mbit/s over a line of 20. So editors use small copies, "proxies",
in a folder `Proxy` beside the originals, under the same name. DaVinci Resolve takes them by
itself, also when they arrive after the film is in the project (within a minute). Every new
project needs one click: Playback, Proxy Handling, Prefer Proxies. Premiere Pro wants to be shown
them ("Attach Proxies"; not tried).

When somebody waits for originals in Resolve although the proxies are there, our app says so and
where to click. It changes nothing in Resolve. It can tell by what Resolve reads (`hint.go`): set
to originals, it reads the beginning of a proxy and never its pictures. Set to proxies, it reads
their pictures as soon as a film is added or a project opened, and the originals only for the
finished film. What somebody only looks at in Resolve's Media Storage does not count, because
Resolve always plays the originals there.

Our app makes them (`core/small`) on the computer that adds a film, one after the other, while
nobody else needs the processor. The others have the proxy long before the film itself, because
small files are sent first. "Make proxies of films" in the app's menu switches it off.

- A proxy has at most Full HD, in H.264 with at most 8 Mbit/s, and a whole picture every half
  second, for quick jumps. It has the same pictures at the same times, the same timecode and all
  sound tracks. Resolve needs that: it refuses a proxy without the timecode of the original, and
  plays the proxy's sound. Sony's cameras keep the timecode in a note of their own (`sonyTime`).
- It reads H.264, H.265, ProRes, DNxHD, DNxHR, CineForm, MPEG-2 and MJPEG. RAW formats can only be
  read by the programs of their makers. Films with transparent parts get none, because a proxy
  would show them black, and films of 12 Mbit/s or less need none. The app names the films that
  cannot have one, and why.
- A film's turn comes when programs here have left the whole disk alone for five seconds. Who
  copies a folder may bring proxies for it, and those count. After an hour it waits no longer.
- Ours have a note inside which version of the film they show (`mark`). When a film is saved again,
  ours is made again. Nobody else's is ever touched.
- A film stays on this computer until its proxy is made, also after it was sent, unless there is
  no room for it. So nothing is read over the line for this, and it goes on after a restart. While
  the box cannot be reached, it waits.
- The box keeps films and proxies together (`core/share/pairs.go`). When somebody moves a film or
  gives it another name, its proxy follows within seconds. One of ours that shows an older version
  goes to `.piccolo/older` for 30 days, or less if the disk gets full, but if a program has only
  changed parts of the film, it stays until there is a newer one. The box looks where something has
  changed, and once a day everywhere. It never touches the owner's files, nor proxies of others. When
  somebody deletes a proxy through a link, the film gets no other. If the owner deletes one on the
  disk itself, it is made again.
- Films that came without one, from phones, from browsers or from the owner, get theirs from any
  Windows computer in the same network as the disk (`core/share/lend.go`, `core/small/lent.go`).
  When that has nothing left to do for its own films, it fetches another one, the newest first,
  and makes the proxy. It does so only on mains power, and the box lets it read only while nobody
  else uses the disk. It takes no film that needs more than half of its free room, and it deletes
  the film as soon as a program needs that room, or after a week without progress. A film from a
  phone or a browser waits for an hour first. Fetching 300 GB at 30 Mbit/s takes 22 hours. None
  are made while less than 50 GB of the disk are free, or less than a tenth of a disk below 500 GB.
- `ffmpeg.exe` does the work, a program of its own. `tools/ffmpeg.sh` builds it from the sources of
  FFmpeg and x264, with only the parts it needs. GitHub builds it again whenever it changes and
  checks that it is the same, byte for byte. It gets the open file and not its name: otherwise
  Windows would let nobody rename the film's folder meanwhile. It gets 2 GB of memory at most (an
  8K film took 1.4), and ends when the app does.

Tried on Dec 28 with the free Resolve 21.2.2 in Windows 11, with films made to look like those of
a Sony, a GoPro, an iPhone, and with ProRes and XDCAM: Resolve took the proxies and showed the
same picture as with the original, at three places in each. It took those of films with 50 to 120
pictures a second too, but not that of a Sony film with 240, where it reads another timecode. Over
a line of 30 Mbit/s the note about unused proxies came 7 to 25 seconds after films were added to a
new project, as soon as they were played on the timeline at the latest. It did not come over a line
of 300, nor with the proxies in use, nor for films that were only looked at, nor while a finished
film was made. Not tried: films from real cameras.
With six threads of a Ryzen 7 8845HS an hour of 4K takes about 40 minutes in H.264 and H.265, and
20 in ProRes.

## Rules that hold it together

- **You can only delete or replace what you have seen.** Every request names the
  versions this computer has seen. If somebody else was faster, both versions
  stay: "scene.aep" and "scene (Mia).aep".
- A person means the version the list shows. A program means the one it read
  last on this computer.
- The owner's files can be opened by everybody and changed by nobody else.
- The box writes down every change before it makes it, never replaces or deletes
  anything (it moves it to `.piccolo/older`), and answers only when the disk has
  it. A file on its way to another place has its own stopover in `.piccolo`.
- What a person saved and what has not been sent yet is never deleted because it cannot be
  read right now. The next start of the app tries again. If only one of the notes about such
  a file cannot be read, all of the file waits: with an older note its end would be missing.
  Each note is a file of its own, because Windows does not replace one that is open.
- **An update must read the notes the version before it has left** (`savedDraft` in
  `core/link/outbox.go`): they are all that is known about files that have not been sent yet.
- What a program has open is one file, whatever its name is by now and whatever has come to
  its old name since. All programs here that have opened the same file share it, so each of
  them reads what the others write (`core/link/open.go`).
- If somebody else has put a file where a program here has read another one, the program does
  not mean theirs until it has read it. Its next save goes beside theirs, not over it. When
  a program has deleted or renamed the file it knows, that place stays free for it for two
  seconds (`strange` in `core/link/outbox.go`, `Vacate` in `tree.go`).
- Many programs save into a file beside the document and then put it in the document's place.
  That renaming ends only when the new file is safe on this computer's disk and noted under its
  new name, so a power cut right after it takes nothing away. If the disk needs more than a
  second for it, the program does not have to wait any longer.
- What a program writes to a file it keeps open is made safe here every few seconds, not only
  when it closes the file. With every part the box is told how long the file is now, and
  everybody else hears that within two seconds, also when nothing more comes after it.
- All files that are on their way share one queue (`nextLocked` in `core/link/outbox.go`).
  What is complete soonest goes first, so a small file does not wait for the big ones, and of
  many films the first is there long before the last. A part that somebody at the other end
  waits for goes before that. With every answer the box says which parts those are, in all
  files that this computer is sending, so a colleague can open any of a hundred films while
  they are being copied in. The price: a very big file that nobody is waiting for waits as
  long as smaller ones keep coming.
- A program that has begun to read one file never goes on in another one. If somebody has
  replaced the file and the box could not keep the older version, reading ends with an error.
  Otherwise a copy could be half of one film and half of another.
- When a file has to go beside somebody else's, the box makes it from the version it still
  keeps. This computer sends only what was changed, and does not have to fetch the rest.
- Whoever waits for a file that is just being completed on the box can give up (`lock` in
  `core/link/outbox.go`). While a program renames something, the driver lets nobody open
  anything, so one that waits without end would stop the whole drive.
- Every note about an unsent file says what this computer's disk certainly has (`Firm`) and
  what has only been written since (`Now`). When only the app was started again, both count.
  After a power cut, or when the computer was restarted, only the first does. The same goes
  for the copies this computer keeps for reading. First the content is made safe, then the
  note that says so is written: one from the time in between must not count as it (`note` in
  `core/link/outbox.go`).
- After a start the box may have all of a file, although nobody here has heard of it. That is
  never older than what is left here, unless a note says so (`Later`): it was changed after
  the box had been told that this is all. Then what is left here goes on as a change of the
  version the box has. So the newer one counts, wherever it is, and what the box has finished
  stays until something newer has taken its place.
- If the box has parts of a file nobody here knows of, because they got there right before a
  power cut, the file is sent again as a whole. Otherwise they would be in it, although
  nobody here sees them.
- The box hears of an upload only after this computer has noted it for good. So after a power
  cut there is always somebody who goes on with it or gives it up, and nobody is left with
  half a file in place of the older one. If this computer has lost the content, it ends the
  upload only as long as the box does not have all of it. The note of a file that was deleted
  or replaced meanwhile stays until the box has confirmed that it ended the upload.
- What programs here have read and written last outlives the app (`core/link/memory.go`),
  because they go on running while it is updated. It is written down before the note about a
  file goes. Without it, the next save would replace a version nobody here has seen, or go
  beside the program's own last one.
- A request that is asked again, because the answer got lost, says so. Otherwise the box
  could take what somebody else has done meanwhile for the answer. And a version of ours
  that may have got to a place that way counts as seen.
- What the box notes about a change must not be safe on the disk before the change
  is. So the notes are never synced on their own, only together with everything else.
- A version name never stands for two contents, also after a crash.
- The box answers the question for news only when there is some. So after a break the app and
  the page ask something else first, to hear at once that it is there again. The app asks less
  and less often while the box is away, and at once when anything else has got through.
- Windows are told to look at a place again, never what somebody believed was
  there (`core/link/news.go`).
- **No read on the drive may wait for Windows' virus scanner.** Before a program gets a file,
  the scanner reads parts of it through our drive. Microsoft Defender looks at two files at a
  time: while both wait for us, no program on that computer can open anything new. If we then
  wait for a file of our own that Defender has to look at first, all of Windows stands still
  until Defender gives up after 8 minutes. So the cache opens, closes and deletes its files
  without holding its lock (`openLocked` and `throwLocked` in `core/link/cache.go`). A read asks
  the box when that takes long, but what the box says is final only when our own file does not
  have it either. And what the scanner reads is here before we answer the opening (`Prepare` in
  `core/link/open.go`): the beginning of a film, the beginning and the end of anything else. It
  does not look at what File Explorer and its helpers open, so those get no such treatment. To
  see such a fault in a test, use files that Windows does not know: put them on a virtual disk
  and connect it again in between.
- File Explorer's own watch on a folder is dead for minutes after the drive was
  away. `SHChangeNotify` reaches it anyway.
- Do not remove the WinFsp driver when the app is uninstalled. That closes File
  Explorer.

Why a driver and not OneDrive's method: with that one, opening a file fetches
all of it first, which is no use for a film of 16 GB.

## Tests

`go test ./...` takes about seven minutes. The long ones:

- `tools/histories.sh 3200 3400`: two people do random
  things to the same few files, 144 histories from each number. With `STRAIGHT=1` in front
  the same over a straight line. From 10000 on, programs also keep files open while other
  things happen to them; from 20000 on, the power goes at their computers now and then.
  `LINE="20 15"` is a line of 20 Mbit/s and 15 ms each way, and with `STILL=50` many files
  arrive while a program still has them open. This test has found most rare losses so far, so
  run a few new numbers after each change in `core/link`. It needs a terminal: a systemd
  service cannot make the networks for the straight line, so look at how many have passed.
- `CUTS=1000+500 go test -run '^TestPowerCut$' ./core/link`: one person's computer loses its
  power at any moment. What was not safe by then is torn page by page, and deleted files come
  back, as on a real disk. `SEEDS=100+48 go test -run TestLikeARealDisk ./core/link` compares
  random actions with a real folder, also when the app is killed.
- `SEEDS=1+16 go test -run TestAtOnce ./core/link`: seven programs of each person at the same
  moment, on the same few files. Run it while the computer is busy with other tests as well:
  some faults only show then.
- `tools/cut.py`: a power cut at any moment at the box, on four kinds of disk, in a small
  virtual machine. What that needs is written at its top.
- The same with `ON=btrfs`, or with `LAZY=8` for a disk that says "saved" while the
  last 8 MB are still in its own memory.
- `GOARCH=386 go test ./core/share`: the TV box has a 32-bit system, this PC not.
- `go test -run TestAnywhere ./cmd/piccolo-share`: the whole way from registering to another
  box, through our relays' own server and a stand-in for Namek that checks what it checks.
- `go test -race ./core/direct`: twelve kinds of visitor network at six kinds of home, for
  browsers and our app, many ports, colleagues one after another, lost packets and lost
  questions, a line that breaks in the middle of a save, a full house, strangers, IPv6 on
  real sockets in a network of its own.
- `STRAIGHT=1 go test ./core/link`: the engine's tests again, over a straight line.
- `GOOS=windows go test -c ./core/link` (and `./core/direct`), then run it in Windows. There
  nothing can be deleted or opened that somebody else holds, a virus scanner for example.
  Linux never shows such faults. All pass there; `TestLongNames` and the line tests that
  need networks of their own are skipped.
- `FFMPEG=FILE go test ./core/small`: proxies with the real program, which `tools/ffmpeg.sh FILE
  here` builds. Without it a stand-in does its work.
- `go test -run TestStraight ./cmd/piccolo-share`: the page through a relay, the film past it.
- `SEEDS=1+8 KILLS=40 PEOPLE=8 go test -run TestManyKilled ./cmd/piccolo-share`

## Known limits

- **Proxies** of films that no program on Windows has saved need a Windows computer in the same
  network as the disk, with our app and mains power. Without one, those films have none.
- A proxy does not help with a film that the editing program cannot read itself. The free Resolve
  for Windows reads H.264 only with 8 bits.
- When a film that the owner has put on the disk directly is moved, its proxy does not follow, nor
  does one that was made before version 0.6. The film gets a new one. If another film then has the
  old name and is as long, or does not say how long it is (MXF, MKV, AVI, some MP4), the old proxy
  stays beside that until a better one is there.
- Whether a film in MXF, MTS, AVI or MKV needs a proxy at all is only known once all of it was
  fetched. The same goes for films that nobody can read. Each is fetched once for that.
- Microsoft Defender reads programs on a disk nearly completely before they start, and also web
  pages, XML and the like. Two of them at once over a slow line hold up all other programs until
  they are here. Other virus scanners have not been tried.
- While our app is being updated, the disks are away for a few seconds. Resolve found its films
  again after that, but stopped answering when the project was changed. So close it first.
- **Power cuts at the box.** Use a disk with Btrfs, as `box/` does: it was right after 230 of
  230 simulated cuts, and ext4 after 120 of 120. exFAT was right after 54 of 60, NTFS after 52
  and FAT32 after 49. A file that is being moved in that moment can be gone there, because these
  disks cannot rename in one step.
- **Careless disks.** Some USB adapters do not tell Linux that the disk has a memory of its own
  ("Assuming drive cache: write through"). Then Linux never asks the disk to empty it, and no
  format is safe in a power cut. `box/90-piccolo-disk.rules` solves that for one adapter. For any
  other, first look whether it obeys, because one that refuses would make every save fail.
  `tools/truth.py` tells, but it writes over the disk, so only use it on an empty one.
- One file bigger than the free space of C: cannot be saved.
- What is still arriving can be read at once, but not changed in place. When its beginning has
  not come after 10 seconds, it is "in use" for a program: Windows renames nothing while
  something is being opened.
- If a computer disappears while it is sending a new file, the half file stays there for 14
  days, marked as still arriving. After a minute anybody can delete it.
- Changing a few bytes of a very large file makes the box copy all of it. Not on a
  Btrfs disk: there both versions share what is the same (300 GB on the TV box: 0.4
  seconds and 0.3 MB).
- Without a line, saving and changing one's own files works. Renaming and
  deleting have to wait. If the line goes just before the box has answered, and stays away for
  half a minute, the program is told that it failed, although it is done.
- Windows keeps one size for a name. If two programs on one computer have two versions of the
  same file open, because somebody has replaced it in between, one of them can be told the
  size of the other's for up to a second. What they read is right (tried on Dec 27).
- "Read last" counts for the whole computer, not for each program. After Effects has a project
  open, somebody else saves it, and Premiere, which shows that project in a film, reads the
  new one. If After Effects saves then, that replaces the other person's version without a
  word. It stays in `.piccolo/older`.
- If somebody else renames a file, or its folder, while a program here has it open, what that
  program writes comes back at the old name, beside the renamed one.
- If our app is killed while a program changes a file in place with several writes, those of the
  last 0.2 seconds may be missing afterwards. When the program has closed the file, all are there.
- If our app is killed while a program has been saving straight over a document for more than 1.5
  seconds, the half document takes its place, as on any disk. The whole one is in
  `.piccolo/older`. Most programs save beside the document and put the new one in its place.
- A power cut or a restart, and a program changes a file in the moment before the box has
  answered for the first time: if the box had finished the file unheard and has no room for the
  version before, that one change is lost. The finished version stays.
- Three rare moments leave a needless second copy, "doc (raj).aep". Nothing is lost, and he is
  told. One: our app is killed in the few milliseconds in which a program's new file takes the
  place of one that has not been sent yet. Then the copy is the older one. Two: the box renames
  or deletes something, its answer gets lost, and our app ends right then. Then the copy can be
  the one he goes on with. The remedy would be to note such a request before it is sent.
  Three: the power goes seconds after a file has arrived, and at the next start a program opens
  it before the box has answered for the first time. It can see an older state then. What it
  changes goes into the copy, and the newer one stays. But if the answer comes after it has opened
  the file and before its first change, the file under it is the newer one from then on, and the
  change goes in there. A program that writes only parts then mixes both, and the newer one as it
  was is in `.piccolo/older`. The remedy would be to let programs wait for that first answer.
- When Windows shuts down, our app makes safe what it can in two seconds. For the rest it notes
  that Windows will do that. If the power goes in just that moment, such a file can have holes.
- What a program changes in place, in a file it keeps open for long, can be sent a second time
  after the line was gone. It arrives right, it only takes longer.
- Many ports are open for three networks at a time, for 20 seconds each. Other visitors who
  need them stay on the relay and try again after ten minutes.
- Whether the home's provider gives every conversation another port, the box learns only
  from visitors. Until then it may open ports in both ways, one after the other. A lookup
  service of ours at a second port would tell it at once.
- In a folder with tens of thousands of files every change is slow, because all
  of the folder is listed again. 16 computers in a folder with 50,000 files need
  950 MB on the box.
- Deleted files stay in everybody's recycle bin on the disk without a limit.

## Licence

AGPL-3.0, see [LICENSE](./LICENSE). It contains these parts by others:

- [WinFsp - Windows File System Proxy, Copyright (C) Bill Zissimopoulos](https://github.com/winfsp/winfsp)
  makes the drive in File Explorer. Its installer is in `cmd/piccolo/winfsp.msi` as it was
  released ([source](https://github.com/winfsp/winfsp/tree/v2.2)), under the GPLv3 with an
  exception for open source software (`cmd/piccolo/winfsp.txt`). The exception ends as soon as
  something closed is linked to it or shipped with it.
- FFmpeg and [x264](https://www.videolan.org/developers/x264.html), under the GPLv2 or later, make
  the proxies. They are a program of their own, `cmd/piccolo/ffmpeg.exe` (`cmd/piccolo/ffmpeg.txt`).
  Their sources, as they were used, are beside every version of the app.
- The font Outfit, under the SIL Open Font License (`core/share/page/OFL.txt`).
- The Go libraries in `go.mod`. The licences of those in the Windows app are in
  `cmd/piccolo/licences.txt`, which the app also puts beside itself.
