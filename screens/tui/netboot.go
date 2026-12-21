package tui

import (
	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/lythka/hao/plan/sys"
	"github.com/lythka/hao/screens/style"
	"github.com/lythka/hao/screens/tui/dialog"
)

// netbootPage installs over a cable: this Mac serves the installer and the MacBook Pro starts from it. At the left what is
// installed, at the right the cable and the steps.
type netbootPage struct {
	cables  []engine.Link
	loading bool
	reads   int
	err     error
	rows    picker // the installation files, then the images that fit
	moved   bool   // the person chose: what hao chose first does not come back
}

type cablesMsg struct {
	n      int
	cables []engine.Link
	err    error
}

func (p *netbootPage) read(m *UI) tea.Cmd {
	p.loading = true
	p.reads++
	n, ctx, nb := p.reads, m.ctx, m.o.NetBoot
	return func() tea.Msg {
		c, err := nb.Cables(ctx)
		return cablesMsg{n, c, err}
	}
}

func (p *netbootPage) result(msg cablesMsg) {
	if msg.n == p.reads {
		p.loading, p.cables, p.err = false, msg.cables, msg.err
	}
}

// live is the wired port with a cable in it, or nil.
func (p *netbootPage) live() *engine.Link {
	for i := range p.cables {
		if p.cables[i].Active {
			return &p.cables[i]
		}
	}
	return nil
}

// offers are the images NetBoot can serve; nil is the installation files.
func (p *netbootPage) offers(m *UI) []*engine.Image {
	out := []*engine.Image{nil}
	for i := range m.images.all {
		if im := &m.images.all[i]; im.Present &&
			(im.Model == "" || netbootEligible(im.Model)) {
			out = append(out, im)
		}
	}
	return out
}

// netbootMac is the only Mac NetBoot has been made for.
// netbootEligible reports whether an Intel Mac can be a NetBoot target.
// T2 Macs and the 2019 iMac are excluded.
func netbootEligible(model string) bool {
	switch model {
	case
		"iMac19,1", "iMac19,2", // 2019 iMac
		"iMacPro1,1", // T2
		"MacBookAir8,1", "MacBookAir8,2", "MacBookAir9,1",
		"MacBookPro15,1", "MacBookPro15,2", "MacBookPro15,3", "MacBookPro15,4",
		"MacBookPro16,1", "MacBookPro16,2", "MacBookPro16,3", "MacBookPro16,4",
		"Macmini8,1",
		"MacPro7,1",
		"iMac20,1", "iMac20,2":
		return false
	default:
		return true
	}
}

const filesRow = "files"

// preselect lists what can be installed again, and chooses the first image for the Mac hao is set up for until the person
// chooses.
func (p *netbootPage) preselect(m *UI) {
	rows := []choice{{id: filesRow, name: "The installation files", value: "built there", quiet: true, about: "the target Mac builds macOS Golden Gate from them"}}
	first := ""
	for _, im := range p.offers(m)[1:] {
		about := "an image: macOS Golden Gate already put together"
		if im.Model != "" {
			about += " for " + im.Model
		}
		rows = append(rows, choice{id: im.Path, name: im.Name, value: engine.HumanSize(im.Bytes), quiet: true, about: about})
		if first == "" && im.Model == m.o.For {
			first = im.Path
		}
	}
	p.rows.set(rows)
	if !p.moved && first != "" {
		p.rows.to(first)
	}
}

// offer is what is chosen: nil is the installation files.
func (p *netbootPage) offer(m *UI) *engine.Image {
	for _, im := range p.offers(m)[1:] {
		if im.Path == p.rows.id() {
			return im
		}
	}
	return nil
}

func (p *netbootPage) ready(m *UI) bool {
	return p.live() != nil && !p.loading && !m.images.loading
}

func (p *netbootPage) key(m *UI, k tea.KeyPressMsg) tea.Cmd {
	switch k.String() {
	case "r":
		return p.read(m)
	case "up", "k":
		p.rows.move(-1)
		p.moved = true
	case "down", "j":
		p.rows.move(1)
		p.moved = true
	case "enter":
		if c := p.live(); c != nil && !p.loading && !m.images.loading {
			im := p.offer(m)
			if im == nil {
				return m.begin(m.o.NetBoot.ServeFiles(*c, p.mac(m).Model), pageNetBoot)
			}
			return m.begin(m.o.NetBoot.Serve(*c, im), pageNetBoot)
		}
	}
	return nil
}

func (p *netbootPage) keys(m *UI) []key.Binding {
	out := []key.Binding{dialog.Key("↑↓", "move", "up", "down")}
	if p.ready(m) {
		out = append(out, dialog.Key("enter", "start NetBoot"))
	}
	return append(out, dialog.Key("r", "look for the cable again"))
}

func (p *netbootPage) view(m *UI, h int) []string {
	out, _ := p.draw(m, h)
	return out
}

// tiles are the cable, what is installed, and the one Mac NetBoot is made for.
func (p *netbootPage) tiles(m *UI) []tile {
	on := surface(&m.look).s
	cable := tile{"Cable", "none found", "connect the two Macs", on.Mark(engine.Fail)}
	switch c := p.live(); {
	case p.loading && len(p.cables) == 0:
		cable = tile{"Cable", "looking", "", ""}
	case p.err != nil:
		cable = tile{"Cable", "not known", "the ports could not be read", on.Mark(engine.Fail)}
	case c != nil:
		cable = tile{"Cable", c.Port, "connected", on.Mark(engine.OK)}
	}
	what, note := "the installation files", "built on the target Mac"
	if im := p.offer(m); im != nil {
		what, note = im.Name, engine.HumanSize(im.Bytes)
	}
	return []tile{
		cable,
		{"Installs", what, note, ""},
		{"For", "All Intel Macs excluding the 2019 iMac and Macs with the T2 Security Chip" +
			"", "T2 Macs and the 2019 iMac excluded", on.Mark(engine.Warn)},
	}
}

// how is how NetBoot goes, W wide: what is under the list in its panel. MORE adds the one Mac it is made for and the
// wired ports of this Mac.
func (p *netbootPage) how(m *UI, on *look, w int, more bool) []string {
	lines := append([]string{on.s.Muted.Render("How it goes")}, steps(on, []string{"Connect the two Macs with an Ethernet cable", "Press enter here and give your password",
		"Restart the target Mac and hold N until a globe appears", "Compare the six digits on both Macs", "Choose the disk on the target Mac"}, min(w, prose))...)
	if !more {
		return lines
	}
	only := "NetBoot supports all Intel Macs except the 2019 iMac and Macs with the T2 Security Chip"

	lines = append(append(lines, ""), words(only+".", w, on.s.Base)...)
	if len(p.cables) == 0 {
		return lines
	}
	var ports [][]string
	for _, c := range p.cables {
		state := on.s.Muted.Render("no cable")
		if c.Active {
			state = on.s.Mark(engine.OK) + on.s.Base.Render(" connected")
			if c.Media != "" {
				state += on.s.Muted.Render(", " + c.Media)
			}
		}
		ports = append(ports, []string{c.Port, c.Device, state})
	}
	return append(append(lines, "", on.s.Muted.Render("Wired ports of this Mac")), style.Grid(ports, w, on.s.Title.PaddingRight(2), on.s.Muted.PaddingRight(2), lipgloss.NewStyle())...)
}

// mac is the Mac whose image the stack draws: the chosen image's, or the one NetBoot is made for.
func (p *netbootPage) mac(m *UI) engine.Choice {
	model := m.o.For
	if im := p.offer(m); im != nil && im.Model != "" {
		model = im.Model
	}

	for _, c := range m.make.macs {
		if c.Model == model && c.Kind != "other" {
			return c
		}
	}
	return engine.Choice{Model: model}
}

// draw is the page in H rows, and where its rows can be clicked: the facts, the work band (what it installs and how it
// goes; at the right the image for its Mac, as the stack draws it), the next band.
func (p *netbootPage) draw(m *UI, h int) ([]string, []hit) {
	s, l, on := m.look.s, m.lay, surface(&m.look)
	facts := factsBand(s, l, p.tiles(m))
	nx := next{}
	if p.ready(m) {
		nx = next{does: "start NetBoot", then: "then the target Mac starts while you hold N"}
	}
	bare := 4 + len(p.rows.rows)
	full := bare + 1 + len(p.how(m, on, l.w-4, false))
	_, f, wk, n := bandRows(h, false, len(facts) > 0, nx.there(), workLeast(l, h, nx.there(), bare, full))
	if f == 0 {
		facts = nil
	}
	y := 0
	if facts != nil {
		y = f + 1
	}
	stride := 0
	left := func(w, h int) []string {
		var rows []string
		lines := p.how(m, on, w-4, true)
		if h > 0 && len(p.rows.rows)+1+len(lines) > h-4 { // the steps before the rest
			lines = p.how(m, on, w-4, false)
		}
		rows, stride = p.rows.fitted(on.s, w-4, h, !m.inMenu, lines)
		return s.Panel("What it installs", "", append([]string{""}, rows...), w, h)
	}
	right := func(w, h int) []string { return imagePanel(m, p.mac(m), nil, w, h) }
	work := panes(l, wk, bare, full, left, right)
	var nb []string
	if n > 0 {
		nb = nx.band(s, l.w)
	}
	return column(h, facts, work, nb), pickerHits(&p.rows, 0, y+3, l.left, stride)
}
