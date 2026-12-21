// Package tui is the hao app's screen: one Bubble Tea model over one job. It knows the job only through package work's
// events, and the rest of the engine through the small interfaces below. DESIGN.md is its design.
package tui

import (
	"context"
	"os/exec"
	"time"

	"github.com/lythka/hao/core/work"
	"github.com/lythka/hao/plan/jobs"
	"github.com/lythka/hao/plan/sys"
	"github.com/lythka/hao/screens/style"
	"github.com/lythka/hao/screens/theme"
)

// Task is a job that is ready to begin, and the words around it. Making one does no IO: the IO is in Work.
type Task struct {
	Plan  work.Plan
	Image *Image // the image the job makes, for the stack; nil: its plan's layers, in order
	Work  func(*jobs.Run) error
	// Leaves says what stopping the job now would leave behind. The question before leaving shows it.
	Leaves func(*jobs.Board) string
	Done   Result
}

// Result is what the screen says when a job has succeeded.
type Result struct {
	Title string       // "The USB installer is ready"
	Facts []engine.Row // what was made
	Next  []string     // what to do now, in order
}

// Choices are the answers of the Make flow.
type Choices struct {
	Mac   engine.Choice
	Drive engine.Drive
	Image *engine.Image // the finished image the installer carries, or nil for the installation files
}

// Brief is what the Plan screen shows before anything happens.
type Brief struct {
	Mac, MacOS string
	Files      int   // still to download
	Download   int64 // their bytes
	Need, Free int64 // free space on this Mac
	Minutes    int   // of work after the downloads; 0 when it is not known
	Statement  string
	Checks     []engine.Check // every check; only the problems are shown
	Target     jobs.Target    // the drive as it is now: what is confirmed, and compared before it is erased
}

// Offer is what the questions show before anything is checked.
type Offer struct {
	Minimum int64    // the smallest drive that can be used
	Writes  int64    // what the installer takes on the drive; 0 when it is not known
	Sources [5]int64 // the bytes that are downloaded from each source (engine.OriginBytes)
	Need    int64    // the room on this Mac the job takes at its peak (engine.Peak); 0 when it is not known
	Minutes int      // of work after the downloads; 0 when it is not known
}

// Installer is the Make flow's side of the engine.
type Installer interface {
	// Offer does no IO.
	Offer() Offer
	// Macs are the answers to the first question. It does no IO.
	Macs() []engine.Choice
	// Drivers are the parts of a Mac and whether the release has drivers for them; none for a model nobody knows. It does no IO.
	Drivers(model string) []engine.Check
	// Image is the image an installer for MODEL carries: its layers, their words and sizes where they were measured, and
	// what the Mac makes itself. It does no IO.
	Image(model string) Image
	// Drives are the external drives, each with the reason it cannot be used.
	Drives(ctx context.Context) ([]engine.Drive, error)
	// Brief checks this Mac and the drive, and says what making the installer takes.
	Brief(ctx context.Context, c Choices) (Brief, error)
	// Recheck says why the drive may not be erased any more, or nil: just after the person typed its name.
	Recheck(ctx context.Context, t jobs.Target) error
	// Make is the job. It checks the drive once more, just before it erases it.
	Make(c Choices, t jobs.Target) Task
}

// Images is the Images screen's side.
type Images interface {
	List(ctx context.Context) ([]engine.Image, error)
	// Suggest is a name for a new image for MAC that none of HAVE has. It does no IO.
	Suggest(have []engine.Image, mac engine.Choice) string
	// Build makes the image NAME for MAC.
	Build(name string, mac engine.Choice) Task
	Verify(im engine.Image) Task
	Delete(im engine.Image) Task
}

// NetBoot is the NetBoot screen's side. The job asks whether the six digits on the target Mac are the ones it shows
// (work.AskYesNo).
type NetBoot interface {
	Cables(ctx context.Context) ([]engine.Link, error)
	Serve(cable engine.Link, image *engine.Image) Task
	ServeFiles(cable engine.Link, model string) Task
}
type NetBootFiles interface {
	FilesCommand(model string) *exec.Cmd
}

// Tools are the Configure and Update panes' side.
type Tools interface {
	Release() []engine.Row // what the release is made of: the four sources with their versions
	About() string         // the rest of what there is to say about it, in Markdown
	Licences() string
	// Signed reports a release whose signature hao has checked. It does no IO.
	Signed() bool
	// Newer asks whether a release newer than this one has been published. An error is "could not ask".
	Newer(ctx context.Context) (Newer, error)
	// Update fetches and checks the newer release N, and puts it in this one's place.
	Update(n Newer) Task
	Verify() Task
	Report() Task
	// Kept says where images and downloads are kept on this Mac, and how much room there is.
	Kept(ctx context.Context) ([]Place, error)
}

// Newer is the answer to whether there is a newer release. Version is "" when this one is the newest.
type Newer struct {
	Version string // "v0.0.2"
	Size    int64  // what updating downloads
	Notes   string // what is new in it, in Markdown
}

// Place is where something of hao's is kept.
type Place struct {
	What  string // "Downloads", "Images"
	Path  string // "~/Library/Caches/hao"
	Bytes int64  // what is there now; 0 when it is not known
	Free  int64  // room left on its volume; 0 when it is not known
}

// Options are what the app is made of.
type Options struct {
	Installer Installer
	Images    Images
	NetBoot   NetBoot
	Tools     Tools

	Version string         // the release: "v0.0.1"
	Channel string         // "beta"
	Note    string         // said in the header: "demo"
	This    engine.ThisMac // the Mac hao runs on, for the first view's tile; zero when it is not known
	Theme   theme.Theme
	Glyphs  style.Tier
	NoColor bool
	Motion  bool
	NoMouse bool   // the mouse selects text in the terminal, not in hao
	For     string // the Mac hao is set up for, by its Model Identifier; "" when none is
	Splash  bool
	Save    func(Prefs) error // keeps the choices of Configure for next time; nil: they are not kept
	Now     func() time.Time
}

// InstallerLeaves is what stopping the installer's job leaves behind, from how far it is.
func InstallerLeaves(b *jobs.Board) string {
	if b.Step(jobs.StepErase).State == work.Waiting {
		return "Nothing is erased yet. What has been downloaded is kept for next time."
	}
	return "The USB drive is erased already and will hold no installer. Downloads and finished parts are kept on this Mac."
}
