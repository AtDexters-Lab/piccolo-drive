// Package wire holds what the box and the computers say to each other.
//
// Everything is plain HTTP so it can pass any relay, and one link opens one
// disk. Paths always start with "/" and use "/" between folders.
package wire

import (
	"slices"
	"strings"
)

const (
	// HeaderName carries the person's name, path-escaped. A link has no
	// sign-up, so this is what the person typed when they opened it.
	HeaderName = "X-Piccolo-Name"
	// HeaderDevice tells two computers of the same person apart.
	HeaderDevice = "X-Piccolo-Device"
	// HeaderClass says how urgent a read is: Waiting, Ahead, Background or Spare.
	HeaderClass = "X-Piccolo-Class"
	// HeaderOnce names a change. Asking again under the same name returns the
	// same answer without doing it twice.
	HeaderOnce = "X-Piccolo-Once"
)

// How urgent a read is. The box sends "Waiting" reads before all others,
// because its internet line is the narrowest part of the whole path.
const (
	Waiting    = 0 // a program is standing still until this arrives
	Ahead      = 1 // the program will probably want this next
	Background = 2 // nice to have

	// Spare is for reading a whole film that needs a small copy. The box answers only
	// while nobody else uses the disk, and only computers in the same home.
	Spare = 4 // package link has a use for 3
)

// Hello describes the disk behind a link.
type Hello struct {
	Disk   string `json:"disk"`   // what people see: "Raj's disk"
	DiskID string `json:"diskId"` // stays the same when the box restarts
	Epoch  string `json:"epoch"`  // changes when the box restarts
	Seq    uint64 `json:"seq"`    // where to start listening for changes
	Size   int64  `json:"size"`
	Free   int64  `json:"free"`
	Tight  bool   `json:"tight,omitempty"` // names can have 255 bytes there, not 255 letters
	// Lookup are servers that tell a visitor where the internet sees it. With
	// them it finds a straight way to the box, past the relay.
	Lookup []string `json:"lookup,omitempty"`
	// Pairs says that the box keeps films and their small copies together, see
	// package films, and that it names films that have none. Older ones do not, and
	// then our app does what it can.
	Pairs bool `json:"pairs,omitempty"`
	// ReadOnly says that with this link everything can be opened and nothing changed.
	ReadOnly bool `json:"readOnly,omitempty"`
}

// Entry is one file or folder.
type Entry struct {
	Name     string `json:"n"`
	Dir      bool   `json:"d,omitempty"`
	Size     int64  `json:"s,omitempty"`
	MTime    int64  `json:"m"`           // milliseconds since 1970
	Ver      string `json:"v,omitempty"` // changes whenever the content changes
	Added    bool   `json:"w,omitempty"` // added through a link, so it may be changed and deleted through one
	By       string `json:"b,omitempty"` // who added it
	Arriving bool   `json:"a,omitempty"` // still on its way from the computer that has it
	Growing  bool   `json:"g,omitempty"` // its final size is not known yet
	Busy     bool   `json:"u,omitempty"` // a program there is writing it right now
	Hidden   bool   `json:"h,omitempty"`
}

// Bin is Windows' name for the recycle bin of a drive. Everybody has their own.
const Bin = "/$RECYCLE.BIN"

// InBin reports whether a path is the bin or something in it.
func InBin(p string) bool {
	return len(p) >= len(Bin) && strings.EqualFold(p[:len(Bin)], Bin) && (len(p) == len(Bin) || p[len(Bin)] == '/')
}

// UploadOf returns the name of the upload a version came from, or "" if the
// file was not added through a link. Versions of one upload differ when a
// program went back and changed a part that had arrived already.
func UploadOf(ver string) string {
	id, ok := strings.CutPrefix(ver, "u")
	if !ok {
		return ""
	}
	id, _, _ = strings.Cut(id, "-")
	return id
}

// SameSave reports whether two versions are the same file as somebody saved it.
func SameSave(a, b string) bool { return a == b || UploadOf(a) != "" && UploadOf(a) == UploadOf(b) }

// A computer names what it has seen at a place as a list of versions. An upload
// of its own counts in whatever version it is, so that one is named as Mine.

// Mine names an upload in all its versions.
func Mine(id string) string { return "*" + id }

// Seen reports whether a list names this version.
func Seen(list, ver string) bool {
	for x := range strings.SplitSeq(list, ",") {
		if x != "" && (x == ver || len(x) > 1 && x[0] == '*' && x[1:] == UploadOf(ver)) {
			return true
		}
	}
	return false
}

// Both joins two lists. If one gets very long, what was seen first is dropped.
func Both(a, b string) string {
	all := strings.Split(a, ",")
	for x := range strings.SplitSeq(b, ",") {
		if !slices.Contains(all, x) {
			all = append(all, x)
		}
	}
	all = slices.DeleteFunc(all, func(x string) bool { return x == "" })
	return strings.Join(all[max(0, len(all)-200):], ",")
}

// Listing is one folder's content.
type Listing struct {
	Path    string  `json:"p"`
	Entries []Entry `json:"e"`
}

// Changes answers "what changed since".
type Changes struct {
	Epoch string   `json:"epoch"`
	Seq   uint64   `json:"seq"`
	Reset bool     `json:"reset,omitempty"` // too much was missed: forget everything and ask again
	Dirs  []string `json:"dirs,omitempty"`  // folders whose content changed
	Free  int64    `json:"free,omitempty"`

	People []string `json:"people,omitempty"` // who else has the disk open, if that was asked for
	Crowd  int64    `json:"crowd,omitempty"`  // changes when they do
}

// Straight answers a browser that wants to come straight to the box.
type Straight struct {
	Answer string `json:"answer"` // SDP
}

// Place says where a file is now. Somebody may move it while the computer that
// has it is still sending it.
type Place struct {
	Path string `json:"path,omitempty"`
	Away bool   `json:"away,omitempty"` // in somebody else's recycle bin
}

// Upload is the state of a file on its way to the disk.
type Upload struct {
	ID   string     `json:"id"`
	Ver  string     `json:"ver"`
	Have int64      `json:"have"`           // bytes that arrived
	Want [][2]int64 `json:"want,omitempty"` // parts somebody is waiting for right now, from-to
	// The same for every file that this computer is sending, also for those it
	// has not come to yet. A box before 0.4.4 does not say this: nil.
	Waits []Wait `json:"waits"`
	Place
}

// Wait is what somebody is waiting for of a file that is on its way.
type Wait struct {
	ID   string     `json:"id"`
	Want [][2]int64 `json:"want"`
}

// Arrived says which parts of a file are on the disk already, or that all of
// it is.
type Arrived struct {
	Parts  [][2]int64 `json:"parts,omitempty"`
	Landed *Entry     `json:"landed,omitempty"`
	Place
}

// Landed is a file that is complete.
type Landed struct {
	Entry
	Place
}

// Problem is what a refused request returns.
type Problem struct {
	Code string `json:"code"`
	Text string `json:"text"`
}

// Codes a Problem can carry.
const (
	NotFound = "not-found"
	NotYours = "not-yours" // the owner put it there; it can be opened but not changed or deleted
	Exists   = "exists"
	Changed  = "changed" // the file is a different version now
	Newer    = "newer"   // what was to be moved is a different version now; it stays where it is
	NotEmpty = "not-empty"
	NotReady = "not-ready" // this part has not arrived from the other computer yet
	Busy     = "busy"      // a program on somebody else's computer is still writing it
	Gone     = "gone"      // somebody has deleted or replaced this file, so it need not be sent any more
	Full     = "full"
	Long     = "long" // the disk does not take such a long name
	Far      = "far"  // only computers in the same home as the disk get this
	Bad      = "bad"
	Broken   = "broken"
)
