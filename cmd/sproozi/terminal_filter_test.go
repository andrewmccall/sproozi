package main

import (
	"bytes"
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
		"OSC 52 write, C1":     {"a\xc2\x9d52;c;ZWNobw==\xc2\x9cb", [2]string{"ab", "a\xc2\x9d52;c;ZWNobw==\xc2\x9cb"}},
		"OSC 52 clear":         {"a\x1b]52;c;\x07b", [2]string{"ab", "a\x1b]52;c;\x07b"}},
		"OSC 52 read":          {"a\x1b]52;c;?\x07b", both("ab")},
		"OSC 52 read, C1":      {"a\xc2\x9d52;pc;?\xc2\x9cb", both("ab")},
		"OSC 52 read, no Pc":   {"a\x1b]52;?\x07b", both("ab")},
		"OSC 52 leading zero":  {"a\x1b]052;p;eA==\x07b", [2]string{"ab", "a\x1b]052;p;eA==\x07b"}},
		"OSC 52 bare":          {"a\x1b]52\x07b", [2]string{"ab", "a\x1b]52\x07b"}},
		"OSC 52 cancelled":     {"a\x1b]52;c;eA\x18b", [2]string{"ab", "a\x1b]52;c;eA\x18b"}},
		"OSC 52 then CSI":      {"a\x1b]52;c;eA==\x1b[31mb", [2]string{"a\x1b[31mb", "a\x1b]52;c;eA==\x1b[31mb"}},
		"OSC 52 unterminated":  {"a\x1b]52;c;eA== b", [2]string{"a b", "a\x1b]52;c;eA== b"}},
		"OSC 52 in tmux passthrough": {"\x1bPtmux;\x1b\x1b]52;c;eA==\x07\x1b\\",
			[2]string{"\x1bPtmux;\x1b\x1b\\", "\x1bPtmux;\x1b\x1b]52;c;eA==\x07\x1b\\"}},
		"40 leading zeros": {"a\x1b]" + zeros + "52;c;eA==\x07b", [2]string{"ab", "a\x1b]" + zeros + "52;c;eA==\x07b"}},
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
}
