package main

import (
	"bytes"
	"io"
	"strings"
)

// maxHeldSequence bounds what terminalFilter holds back while it decides
// whether an OSC sequence writes or reads the clipboard: the introducer, the
// start of its parameters and any control characters among them. A sequence
// still undecided at this size is dropped.
const maxHeldSequence = 256

const (
	esc = 0x1b
	bel = 0x07
	can = 0x18
	sub = 0x1a
	del = 0x7f
	// c1Lead begins the UTF-8 encoding of a C1 control: C2 9D is OSC, C2 9B
	// is CSI and C2 9C is ST.
	c1Lead = 0xc2
)

type filterState uint8

const (
	// filterGround passes bytes.
	filterGround filterState = iota
	// filterIntroducer holds ESC, and any control characters after it, or C2,
	// which may begin a sequence.
	filterIntroducer
	// filterOSC holds an OSC introducer and the start of its parameters.
	filterOSC
	// filterOSCEnd also holds the ESC or C2 that may end it as ST.
	filterOSCEnd
	// filterDropping drops a clipboard sequence's parameters.
	filterDropping
	// filterDroppingEnd holds the ESC or C2 that may end it as ST.
	filterDroppingEnd
	// filterCSI passes a control sequence and reads its DEC private modes.
	filterCSI
)

type verdict uint8

const (
	undecided verdict = iota
	pass
	drop
)

// clipboardCodes are the OSC codes that can write or read a clipboard: OSC
// 52, kitty's clipboard protocol (5522) and iTerm2's proprietary codes (1337),
// only some of which touch the clipboard.
var clipboardCodes = []string{"52", "1337", "5522"}

// iTerm2's OSC 1337 commands that write its pasteboard.
var itermClipboard = []string{"CopyToClipboard", "EndCopy", "Copy"}

// terminalFilter passes a session's terminal output to the user's terminal
// without the sequences that write or read this machine's clipboard: OSC 52,
// kitty's OSC 5522, and iTerm2's OSC 1337 CopyToClipboard, EndCopy and Copy.
// The agent is untrusted: text it put on the clipboard would run on this
// machine when the user pastes it into a shell, and a read would send the
// clipboard to the agent. allowClipboard passes writes; reads are always
// dropped.
//
// A dropped sequence ends at BEL, ST (ESC \ or the UTF-8 C1 control), CAN or
// SUB, or at any byte that cannot be part of its parameters, which then
// passes. Every other byte passes unchanged and in order. It holds back at
// most maxHeldSequence bytes, so a sequence split across writes is
// recognised, and an unterminated one costs no memory.
//
// It reads a sequence as a terminal does. A terminal acts on or ignores a
// control character inside a sequence and reads on, so one there hides
// nothing: ESC NUL ] 5 NUL 2 is OSC 52. tmux removes an ESC that begins
// neither ESC ESC nor ST from what it passes through to the terminal outside
// it, so an undecided sequence that such an ESC interrupts is dropped.
//
// It also follows the alternate screen: alternateScreen is the DEC private
// mode (47, 1047 or 1049) that last switched the terminal to it, or 0 when
// the session's output last left it or never entered it.
type terminalFilter struct {
	out             io.Writer
	allowClipboard  bool
	alternateScreen int

	state filterState
	held  []byte
	pass  []byte
	// params are the held OSC's parameters, without control characters.
	params []byte
	// The control sequence being read: whether it is a DEC private mode
	// sequence, the parameter being read and the last alternate screen
	// parameter in it.
	private, invalid, first bool
	param, alternate        int
}

func (f *terminalFilter) Write(p []byte) (int, error) {
	f.pass = f.pass[:0]
	for _, b := range p {
		f.step(b)
	}
	if len(f.pass) > 0 {
		if _, err := f.out.Write(f.pass); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

// step reads one byte of output; each state's reader says whether the byte
// is to be read again in the state it left.
func (f *terminalFilter) step(b byte) {
	for again := true; again; {
		switch f.state {
		case filterGround:
			again = f.ground(b)
		case filterIntroducer:
			again = f.introducer(b)
		case filterOSC:
			again = f.osc(b)
		case filterOSCEnd:
			again = f.oscEnd(b)
		case filterDropping:
			again = f.dropping(b)
		case filterDroppingEnd:
			again = f.droppingEnd(b)
		case filterCSI:
			again = f.csi(b)
		}
	}
}

func (f *terminalFilter) ground(b byte) bool {
	if b == esc || b == c1Lead {
		f.held = append(f.held[:0], b)
		f.state = filterIntroducer
	} else {
		f.pass = append(f.pass, b)
	}
	return false
}

// skipped reports a control character that a terminal acts on or ignores
// inside an escape or control sequence without leaving it: every C0 control
// but CAN, SUB and ESC, and DEL. BEL is one, except in an OSC, which it ends.
func skipped(b byte) bool {
	return b < 0x20 && b != can && b != sub && b != esc || b == del
}

func (f *terminalFilter) introducer(b byte) bool {
	escape := f.held[0] == esc
	switch {
	case escape && skipped(b):
		f.held = append(f.held, b)
		if len(f.held) >= maxHeldSequence {
			f.held = f.held[:0]
			f.state = filterGround
		}
		return false
	case escape && b == ']' || b == 0x9d:
		// tmux passes C2 ESC 9D through as C2 9D, so 9D after ESC counts too.
		f.held = append(f.held, b)
		f.params = f.params[:0]
		f.state = filterOSC
		return false
	case escape && b == '[' || !escape && b == 0x9b:
		f.held = append(f.held, b)
		f.release()
		f.state = filterCSI
		f.private, f.invalid, f.first, f.param, f.alternate = false, false, true, 0, 0
		return false
	case escape && b == 'c':
		// A full reset leaves the alternate screen.
		f.alternateScreen = 0
	}
	f.release()
	return true
}

func (f *terminalFilter) osc(b byte) bool {
	ending := b == bel || b == can || b == sub
	if !ending {
		f.held = append(f.held, b)
		if b == esc || b == c1Lead {
			f.state = filterOSCEnd
			return false
		}
		if !skipped(b) {
			f.params = append(f.params, b)
		}
	}
	f.decide(ending)
	return ending
}

// oscEnd reads the byte after an ESC or C2 in an undecided OSC: the sequence
// is complete if they are ST, and dropped if not.
func (f *terminalFilter) oscEnd(b byte) bool {
	lead := f.held[len(f.held)-1]
	if stringTerminator(lead, b) {
		f.decide(true)
	} else {
		f.state = filterDropping
	}
	if f.state == filterDropping {
		f.held = append(f.held[:0], lead)
		f.state = filterDroppingEnd
	}
	return true
}

// decide passes or drops the OSC being held, or holds it for more; complete
// says no more will come.
func (f *terminalFilter) decide(complete bool) {
	v := classifyOSC(f.params, complete, f.allowClipboard)
	if v == undecided && (complete || len(f.held) >= maxHeldSequence) {
		v = drop
	}
	switch v {
	case pass:
		f.release()
	case drop:
		f.held = f.held[:0]
		f.state = filterDropping
	}
}

// stringTerminator reports ST: ESC \ or the UTF-8 C1 control.
func stringTerminator(lead, b byte) bool {
	return lead == esc && b == '\\' || lead == c1Lead && b == 0x9c
}

func (f *terminalFilter) dropping(b byte) bool {
	switch {
	case b == bel || b == can || b == sub:
		f.state = filterGround
	case b == esc || b == c1Lead:
		f.held = append(f.held[:0], b)
		f.state = filterDroppingEnd
	case !sequenceParameter(b):
		f.state = filterGround
		return true
	}
	return false
}

func (f *terminalFilter) droppingEnd(b byte) bool {
	if stringTerminator(f.held[0], b) {
		f.held = f.held[:0]
		f.state = filterGround
		return false
	}
	// Not ST: the held byte begins what follows the sequence.
	f.state = filterIntroducer
	return true
}

func (f *terminalFilter) csi(b byte) bool {
	if b == esc || b >= 0x80 {
		f.state = filterGround
		return true
	}
	f.pass = append(f.pass, b)
	f.controlSequence(b)
	return false
}

// controlSequence reads one byte of a control sequence that passes, and
// records an alternate screen it switches.
func (f *terminalFilter) controlSequence(b byte) {
	if skipped(b) {
		return
	}
	first := f.first
	f.first = false
	switch {
	case b >= '0' && b <= '9':
		f.param = min(f.param*10+int(b-'0'), 1<<16)
	case b == ';' || b == ':':
		f.endParameter()
	case b == '?' && first:
		f.private = true
	case b >= 0x3c && b <= 0x3f, b >= 0x20 && b <= 0x2f:
		f.invalid = true
	case b >= 0x40 && b <= 0x7e:
		f.endParameter()
		f.state = filterGround
		if !f.private || f.invalid || f.alternate == 0 {
			return
		}
		switch b {
		case 'h':
			f.alternateScreen = f.alternate
		case 'l':
			f.alternateScreen = 0
		}
	case b == can || b == sub:
		f.state = filterGround
	}
}

func (f *terminalFilter) endParameter() {
	if f.param == 47 || f.param == 1047 || f.param == 1049 {
		f.alternate = f.param
	}
	f.param = 0
}

// release passes the held bytes; the byte being read is then read again.
func (f *terminalFilter) release() {
	f.pass = append(f.pass, f.held...)
	f.held = f.held[:0]
	f.state = filterGround
}

// classifyOSC decides an OSC sequence from its parameters so far; complete
// says no more will come.
func classifyOSC(params []byte, complete, allowClipboard bool) verdict {
	if len(params) == 0 && !complete {
		return undecided
	}
	digits := 0
	for digits < len(params) && params[digits] >= '0' && params[digits] <= '9' {
		digits++
	}
	if digits == 0 {
		return pass
	}
	code := strings.TrimLeft(string(params[:digits]), "0")
	rest := params[digits:]
	if len(rest) == 0 && !complete {
		for _, c := range clipboardCodes {
			if strings.HasPrefix(c, code) {
				return undecided
			}
		}
		return pass
	}
	switch code {
	case "52":
		if !allowClipboard {
			return drop
		}
		return osc52(rest, complete)
	case "5522":
		if !allowClipboard {
			return drop
		}
		return kittyClipboard(rest, complete)
	case "1337":
		return itermCommand(rest, complete, allowClipboard)
	}
	return pass
}

// osc52 tells an OSC 52 write (pass) from a read (drop): "52;Pc;?" asks for
// the clipboard. Any "?" before the data counts as a read.
func osc52(rest []byte, complete bool) verdict {
	if bytes.IndexByte(rest, '?') >= 0 {
		return drop
	}
	if i := bytes.IndexByte(rest, ';'); i == 0 {
		if j := bytes.IndexByte(rest[1:], ';'); j >= 0 && len(rest) > j+2 {
			return pass
		}
	}
	if complete {
		return pass
	}
	return undecided
}

// kittyClipboard tells a write (pass) from a read (drop) in kitty's
// "5522;metadata;payload", whose metadata is colon-separated key=value pairs.
func kittyClipboard(rest []byte, complete bool) verdict {
	if len(rest) == 0 || rest[0] != ';' {
		return drop
	}
	metadata := rest[1:]
	end := bytes.IndexByte(metadata, ';')
	if end < 0 {
		if !complete {
			return undecided
		}
		end = len(metadata)
	}
	for field := range strings.SplitSeq(string(metadata[:end]), ":") {
		if strings.EqualFold(field, "type=read") {
			return drop
		}
	}
	return pass
}

// itermCommand decides an OSC 1337 sequence: only the commands that write
// iTerm2's pasteboard are clipboard writes.
func itermCommand(rest []byte, complete, allowClipboard bool) verdict {
	if len(rest) == 0 && complete || len(rest) > 0 && rest[0] != ';' {
		return pass
	}
	if len(rest) == 0 {
		return undecided
	}
	command := string(rest[1:])
	end := strings.IndexByte(command, '=')
	if end < 0 && !complete {
		for _, name := range itermClipboard {
			if len(command) <= len(name) && strings.EqualFold(name[:len(command)], command) {
				return undecided
			}
		}
		return pass
	}
	if end >= 0 {
		command = command[:end]
	}
	for _, name := range itermClipboard {
		if strings.EqualFold(name, command) {
			if allowClipboard {
				return pass
			}
			return drop
		}
	}
	return pass
}

// sequenceParameter reports whether b can be part of a dropped sequence's
// parameters: letters, digits, base64, separators and the query "?".
func sequenceParameter(b byte) bool {
	return b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z' || b >= '0' && b <= '9' ||
		strings.IndexByte("+/=;:?.-_", b) >= 0
}
