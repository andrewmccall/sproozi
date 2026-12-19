package main

import (
	"bytes"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// filtered feeds parts to a terminalFilter and returns what it passed.
func filtered(t *testing.T, allowClipboard bool, parts ...string) (string, *terminalFilter) {
	t.Helper()
	var out bytes.Buffer
	f := &terminalFilter{out: &out, allowClipboard: allowClipboard}
	for _, part := range parts {
		if n, err := f.Write([]byte(part)); err != nil || n != len(part) {
			t.Fatalf("Write returned %d, %v", n, err)
		}
	}
	return out.String(), f
}

// TestTerminalFilter feeds each case whole, split at every byte, and one byte
// at a time: clipboard sequences are dropped however the terminal would end
// them, writes pass when allowed, reads never do, and every other byte passes
// unchanged and in order.
func TestTerminalFilter(t *testing.T) {
	zeros := strings.Repeat("0", 40)
	type filterCase struct {
		in   string
		want [2]string // without, then with --allow-clipboard
	}
	// same passes unchanged; both is the same output with or without the flag.
	same := func(s string) filterCase { return filterCase{s, [2]string{s, s}} }
	both := func(s string) [2]string { return [2]string{s, s} }
	for name, tc := range map[string]filterCase{
		"plain text and UTF-8": same("héllo £ 日本 \x1b[1;31mred\x1b[0m\r\n"),
		"OSC 52 write, BEL":    {"a\x1b]52;c;ZWNobw==\x07b", [2]string{"ab", "a\x1b]52;c;ZWNobw==\x07b"}},
		"OSC 52 write, ST":     {"a\x1b]52;c;ZWNobw==\x1b\\b", [2]string{"ab", "a\x1b]52;c;ZWNobw==\x1b\\b"}},
		"OSC 52 write, C1": {"a\xc2\x9d52;c;ZWNobw==\xc2\x9cb",
			[2]string{"ab", "a\xc2\x9d52;c;ZWNobw==\xc2\x9cb"}},
		"OSC 52 clear":        {"a\x1b]52;c;\x07b", [2]string{"ab", "a\x1b]52;c;\x07b"}},
		"OSC 52 read":         {"a\x1b]52;c;?\x07b", both("ab")},
		"OSC 52 read, C1":     {"a\xc2\x9d52;pc;?\xc2\x9cb", both("ab")},
		"OSC 52 read, no Pc":  {"a\x1b]52;?\x07b", both("ab")},
		"OSC 52 leading zero": {"a\x1b]052;p;eA==\x07b", [2]string{"ab", "a\x1b]052;p;eA==\x07b"}},
		"OSC 52 bare":         {"a\x1b]52\x07b", [2]string{"ab", "a\x1b]52\x07b"}},
		"OSC 52 cancelled":    {"a\x1b]52;c;eA\x18b", [2]string{"ab", "a\x1b]52;c;eA\x18b"}},
		"OSC 52 then CSI":     {"a\x1b]52;c;eA==\x1b[31mb", [2]string{"a\x1b[31mb", "a\x1b]52;c;eA==\x1b[31mb"}},
		"OSC 52 unterminated": {"a\x1b]52;c;eA== b", [2]string{"a b", "a\x1b]52;c;eA== b"}},
		"OSC 52 in tmux passthrough": {"\x1bPtmux;\x1b\x1b]52;c;eA==\x07\x1b\\",
			[2]string{"\x1bPtmux;\x1b\x1b\\", "\x1bPtmux;\x1b\x1b]52;c;eA==\x07\x1b\\"}},
		// A terminal reads on past a control character inside a sequence.
		"NUL in the code":     {"a\x1b]5\x002;c;eA==\x07b", [2]string{"ab", "a\x1b]5\x002;c;eA==\x07b"}},
		"DEL in the code":     {"a\x1b]5\x7f2;c;eA==\x07b", [2]string{"ab", "a\x1b]5\x7f2;c;eA==\x07b"}},
		"NUL after ESC":       {"a\x1b\x00]52;c;eA==\x07b", [2]string{"ab", "a\x1b\x00]52;c;eA==\x07b"}},
		"line feed after ESC": {"a\x1b\r\n]52;c;eA==\x07b", [2]string{"ab", "a\x1b\r\n]52;c;eA==\x07b"}},
		"BEL after ESC":       {"a\x1b\x07]52;c;eA==\x07b", [2]string{"ab", "a\x1b\x07]52;c;eA==\x07b"}},
		"NUL in the code, C1": {"a\xc2\x9d5\x002;c;eA==\xc2\x9cb",
			[2]string{"ab", "a\xc2\x9d5\x002;c;eA==\xc2\x9cb"}},
		"NUL in a read": {"a\x1b]5\x002;c;\x00?\x07b", [2]string{"a\x00?\x07b", "ab"}},
		"NUL in a kitty write": {"a\x1b]55\x0022;type=write;eA==\x07b",
			[2]string{"ab", "a\x1b]55\x0022;type=write;eA==\x07b"}},
		"NUL in a kitty read": {"a\x1b]5522;type=\x00read\x07b", [2]string{"a\x00read\x07b", "ab"}},
		"NUL in an iTerm2 copy": {"a\x1b]13\x0037;Co\x00py=:eA==\x07b",
			[2]string{"ab", "a\x1b]13\x0037;Co\x00py=:eA==\x07b"}},
		"NUL in tmux passthrough": {"\x1bPtmux;\x1b\x1b\x00]5\x002;c;eA==\x07\x1b\\",
			[2]string{"\x1bPtmux;\x1b\x1b\\", "\x1bPtmux;\x1b\x1b\x00]5\x002;c;eA==\x07\x1b\\"}},
		// tmux removes a lone ESC from what it passes through, so these reach
		// the terminal outside it as OSC 52.
		"ESC in the code, passed through":     {"\x1b\x1b]5\x1b2;c;eA==\x07", both("\x1b\x1b2;c;eA==\x07")},
		"ESC before the code, passed through": {"\x1b\x1b]\x1b52;c;eA==\x07", both("\x1b\x1b52;c;eA==\x07")},
		"ESC in the C1 control, passed through": {"\xc2\x1b\x9d52;c;eA==\x07",
			[2]string{"\xc2", "\xc2\x1b\x9d52;c;eA==\x07"}},
		"OSC 52 clear, ST": {"a\x1b]52;c;\x1b\\b", [2]string{"ab", "a\x1b]52;c;\x1b\\b"}},
		"controls in other sequences": same("\x1b\x00]0;t\x00\x07\x1b]\x008;;x\x1b\\\x1b\x07[3\x001m\x1b\r\n" +
			"\x1b]5\x00;0;red\x07\x1b\x00c"),
		"40 leading zeros": {"a\x1b]" + zeros + "52;c;eA==\x07b",
			[2]string{"ab", "a\x1b]" + zeros + "52;c;eA==\x07b"}},
		"kitty write": {"a\x1b]5522;type=write:mime=dGV4dC9wbGFpbg==\x1b\\\x1b]5522;type=wdata;ZWNobw==\x1b\\b",
			[2]string{"ab", "a\x1b]5522;type=write:mime=dGV4dC9wbGFpbg==\x1b\\\x1b]5522;type=wdata;ZWNobw==\x1b\\b"}},
		"kitty read":          {"a\x1b]5522;id=x:type=read;Lg==\x1b\\b", both("ab")},
		"kitty read, no data": {"a\x1b]5522;type=read\x07b", both("ab")},
		"iTerm2 copy markers": {"\x1b]1337;CopyToClipboard=\x07text\x1b]1337;EndCopy\x07",
			[2]string{"text", "\x1b]1337;CopyToClipboard=\x07text\x1b]1337;EndCopy\x07"}},
		"iTerm2 named copy": {"\x1b]1337;copytoclipboard=find\x1b\\x",
			[2]string{"x", "\x1b]1337;copytoclipboard=find\x1b\\x"}},
		"iTerm2 Copy": {"\x1b]1337;Copy=:ZWNobw==\x07x", [2]string{"x", "\x1b]1337;Copy=:ZWNobw==\x07x"}},
		"iTerm2 other commands": same("\x1b]1337;SetUserVar=a=Yg==\x07\x1b]1337;CurrentDir=/tmp\x07" +
			"\x1b]1337;File=name=eA==;inline=1:eA==\x07\x1b]1337;CopyX\x07\x1b]1337;Cop\x07\x1b]1337\x07"),
		"title":     same("\x1b]0;title\x07\x1b]2;t\x1b\\\x1b]0;£ ©\x07"),
		"hyperlink": same("\x1b]8;;https://x/\x1b\\link\x1b]8;;\x1b\\"),
		"other codes near clipboard ones": same("\x1b]5;0;red\x07\x1b]520;x\x07\x1b]53\x07\x1b]1" + zeros +
			"\x07\x1b]133;A\x07\x1b]552\x07\x1b]13\x07"),
		"OSC without a code": same("\x1b];x\x07\x1b]\x07"),
		"escape sequences":   same("\x1b\x1b[?1049h\x1b7\x1b=\x1bP+q544e\x1b\\\x1b[>4;1m\xc2\x9b31m"),
	} {
		t.Run(name, func(t *testing.T) {
			for i, allow := range []bool{false, true} {
				want := tc.want[i]
				check := func(how string, parts ...string) {
					t.Helper()
					if got, _ := filtered(t, allow, parts...); got != want {
						t.Errorf("allow clipboard %v, %s: terminal received %q, want %q", allow, how, got, want)
					}
				}
				check("whole", tc.in)
				for at := 1; at < len(tc.in); at++ {
					check("split at "+strconv.Itoa(at), tc.in[:at], tc.in[at:])
				}
				check("byte by byte", strings.Split(tc.in, "")...)
			}
		})
	}
}

// TestTerminalFilterIsBounded: an unterminated clipboard sequence holds no
// output, the first byte that cannot belong to it passes, and a sequence
// still undecided at maxHeldSequence bytes is dropped, not held.
func TestTerminalFilterIsBounded(t *testing.T) {
	for _, allow := range []bool{false, true} {
		var out bytes.Buffer
		f := &terminalFilter{out: &out, allowClipboard: allow}
		if _, err := f.Write([]byte("a\x1b]52;c;?")); err != nil {
			t.Fatal(err)
		}
		chunk := bytes.Repeat([]byte("QUFB"), 1024)
		for range 1024 {
			if _, err := f.Write(chunk); err != nil {
				t.Fatal(err)
			}
			if len(f.held) > maxHeldSequence || out.Len() != 1 {
				t.Fatalf("allow clipboard %v: filter holds %d bytes and passed %q", allow, len(f.held), out.String())
			}
		}
		if _, err := f.Write([]byte("\r\nprompt$ ")); err != nil {
			t.Fatal(err)
		}
		if out.String() != "a\r\nprompt$ " {
			t.Errorf("allow clipboard %v: terminal received %q, want %q", allow, out.String(), "a\r\nprompt$ ")
		}
	}
	// Selection letters or metadata that never reach a decision, and leading
	// zeros that never reach a code, are dropped at the bound.
	for name, start := range map[string]string{
		"OSC 52 selection": "\x1b]52;" + strings.Repeat("c", maxHeldSequence),
		"kitty metadata":   "\x1b]5522;id=" + strings.Repeat("x", maxHeldSequence),
		"leading zeros":    "\x1b]" + strings.Repeat("0", maxHeldSequence),
	} {
		got, f := filtered(t, true, start, ";ZWNobw==\x07after")
		if got != "after" || len(f.held) != 0 {
			t.Errorf("%s: terminal received %q, want %q", name, got, "after")
		}
	}
	// An ESC followed by nothing but control characters is dropped with them,
	// so the terminal prints what follows as text.
	got, f := filtered(t, false, "\x1b"+strings.Repeat("\x00", 2*maxHeldSequence), "]52;c;eA==\x07")
	if want := strings.Repeat("\x00", maxHeldSequence+1) + "]52;c;eA==\x07"; got != want || len(f.held) != 0 {
		t.Errorf("ESC and controls: terminal received %q, want %q", got, want)
	}
}

// A control character inside a mode change does not hide an alternate screen
// the session switched to or left.
func TestTerminalFilterFollowsTheAlternateScreenPastControls(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]int{
		"\x1b[\x00?1049h":                  1049,
		"\x1b\x00[?10\x7f4\x079h":          1049,
		"\x1b[?1049h\x1b\r[?1\n049\x00l":   0,
		"\x1b[?1047h\x1b\x00c":             0,
		"\x1b[?10\x1849h":                  0,
		"\xc2\x9b\x00?47h":                 47,
		"\x1b[?1049h\x1b]52;c;\x1b[?1049l": 0,
	} {
		got, f := filtered(t, false, strings.Split(in, "")...)
		if f.alternateScreen != want {
			t.Errorf("%q: alternate screen %d, want %d", in, f.alternateScreen, want)
		}
		if !strings.Contains(in, "]") && got != in {
			t.Errorf("terminal received %q, want %q", got, in)
		}
	}
}

// terminalModel reads output as a terminal does, by the DEC state table that
// xterm, tmux and most others follow: controls inside a sequence are acted on
// or ignored, and ESC, CAN, SUB and C1 controls leave any state.
type terminalModel struct {
	oscs            []string // each OSC string it acted on
	alternateScreen int
}

func (m *terminalModel) read(s string) {
	state, text := byte(0), "" // state is the introducer's final byte, ESC, or 0
	leave := func() {
		if state == ']' {
			m.oscs = append(m.oscs, text)
		}
		state, text = 0, ""
	}
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b == c1Lead && i+1 < len(s) && s[i+1] >= 0x80 && s[i+1] <= 0x9f {
			leave()
			i++
			switch s[i] {
			case 0x9d:
				state = ']'
			case 0x9b:
				state = '['
			}
			continue
		}
		switch {
		case b == esc:
			leave()
			state = esc
		case b == can || b == sub || b == bel && state == ']':
			leave()
		case b < 0x20 || b == 0x7f: // acted on or ignored, in any state
		case state == esc:
			state = 0
			switch b {
			case ']', '[':
				state = b
			case 'c':
				m.alternateScreen = 0
			case ' ', '#', '(':
				state = '('
			}
		case state == '(':
			state = 0
		case state == '[' && b >= 0x80:
			state, text = 0, ""
		case state == '[' && b >= 0x40:
			m.mode(text, b)
			state, text = 0, ""
		case state != 0:
			text += string([]byte{b})
		}
	}
}

func (m *terminalModel) mode(params string, final byte) {
	params, private := strings.CutPrefix(params, "?")
	if !private || strings.Trim(params, "0123456789;:") != "" {
		return
	}
	for param := range strings.FieldsFuncSeq(params, func(r rune) bool { return r == ';' || r == ':' }) {
		if param = strings.TrimLeft(param, "0"); param != "47" && param != "1047" && param != "1049" {
			continue
		}
		switch final {
		case 'h':
			m.alternateScreen, _ = strconv.Atoi(param)
		case 'l':
			m.alternateScreen = 0
		}
	}
}

// tmuxPassthrough is what tmux writes to the terminal outside it for the body
// of a passthrough sequence: it removes each ESC and keeps the byte after it.
func tmuxPassthrough(s string) string {
	var out strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == esc {
			if i++; i == len(s) || s[i] == '\\' {
				break
			}
		}
		out.WriteByte(s[i])
	}
	return out.String()
}

// clipboardUse names how an OSC string uses the clipboard, if it does.
func clipboardUse(osc string) string {
	code, rest, _ := strings.Cut(osc, ";")
	switch strings.TrimLeft(code, "0") {
	case "52":
		if _, data, _ := strings.Cut(rest, ";"); data == "?" {
			return "read"
		}
		return "write"
	case "5522":
		metadata, _, _ := strings.Cut(rest, ";")
		if slices.Contains(strings.Split(metadata, ":"), "type=read") {
			return "read"
		}
		return "write"
	case "1337":
		if command, _, _ := strings.Cut(rest, "="); slices.Contains(itermClipboard, command) {
			return "write"
		}
	}
	return ""
}

// TestTerminalFilterAgreesWithATerminal feeds random sequences, built from the
// pieces of the ones that matter, to the filter and what it passes to a model
// of a terminal, and of a terminal outside tmux. Neither may act on a
// clipboard sequence, however the output is split.
func TestTerminalFilterAgreesWithATerminal(t *testing.T) {
	t.Parallel()
	pieces := []string{
		"\x1b", "\x1b", "\x1b", "]", "]", "[", "\xc2\x9d", "\xc2\x9b", "\xc2\x9c", "\xc2", "\x9d", "\\", "\x07",
		"\x00", "\x00", "\n", "\x7f", "\x18", "\x1a", "5", "2", "52", "52", "0",
		"5522", "1337", "13", "37", ";", ";", ";c;", "?", "?1049",
		"47", "h", "l", "c", "type=", "read", "type=read", "Copy", "Co", "py", "=", ":",
		"eA==", "P", "tmux;", " ", "é", "\xff", "m",
	}
	random := rand.New(rand.NewPCG(1, 2))
	for range modelCases {
		var in strings.Builder
		for range 1 + random.IntN(14) {
			in.WriteString(pieces[random.IntN(len(pieces))])
		}
		for _, allow := range []bool{false, true} {
			s := in.String()
			got, f := filtered(t, allow, s)
			if bytewise, _ := filtered(t, allow, strings.Split(s, "")...); bytewise != got {
				t.Fatalf("%q: whole %q, byte by byte %q", s, got, bytewise)
			}
			if !strings.ContainsAny(s, "]") && !strings.Contains(s, "\x9d") && got+string(f.held) != s {
				t.Fatalf("%q holds no OSC, but the terminal received %q", s, got)
			}
			var direct, outside terminalModel
			direct.read(got)
			outside.read(tmuxPassthrough(got))
			for _, osc := range append(direct.oscs, outside.oscs...) {
				if use := clipboardUse(osc); use == "read" || use == "write" && !allow {
					t.Fatalf("allow clipboard %v, %q: terminal received %q and acted on the clipboard %s %q", allow, s, got, use, osc)
				}
			}
			if f.alternateScreen != direct.alternateScreen {
				t.Fatalf("%q: terminal received %q, alternate screen %d, want %d", s, got,
					f.alternateScreen, direct.alternateScreen)
			}
		}
	}
}

// modelCases is how many random sequences the terminal model reads.
const modelCases = 50_000
