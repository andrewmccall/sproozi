# 0085: Attach drops clipboard sequences and restores the terminal on every exit

Status: accepted
Date: 2026-12-05

## Problem and constraints

`sproozi attach`, and `run` and `resume` when they attach, put the user's
terminal in raw mode and write the session's terminal output to it. The
output comes from the harness in the sandbox, whether the session runs on
this machine or in a cluster. The agent is untrusted, and a prompt injection
can steer it, but its output was written to the user's terminal unchanged.
The review of 2026-12-05 (finding home-cli-2) found two problems:

- **Clipboard.** An agent could print `ESC ] 52 ; c ; BASE64 BEL`. Many
  terminals then set the host clipboard, and some allow it by default. Text
  the user then pastes into a host shell runs on the host. Where a terminal
  answers clipboard reads (`ESC ] 52 ; c ; ? BEL`), the host clipboard would
  go into the agent's input.
- **Terminal state.** On detach, the reset left focus reporting on, along
  with the alternate screen, two mouse encodings, application cursor keys and
  keypad, synchronized output and all but one kitty keyboard level. An
  attachment that ended with an error, a lost connection, a signal or a panic
  wrote no reset at all. The owner saw stray characters in the shell after
  leaving a session in the background: focus reports and terminal replies that
  arrived after attach had stopped reading.

Constraints:

- Harnesses draw full terminal interfaces and use many sequences: colours,
  cursor movement, titles, hyperlinks, mouse and keyboard modes. A filter must
  pass all of them unchanged, including UTF-8.
- Output arrives in frames that split sequences at arbitrary bytes. Holding
  output back delays the screen, and an unterminated sequence must not grow
  memory or stop output.
- The CLI cannot ask the terminal what modes are on. It knows only what the
  session's output asked for.

## Decision

**Drop clipboard sequences on the user's machine.** `attachTerminal` in the
CLI passes the session's output through `terminalFilter`
([`cmd/sproozi/terminal_filter.go`](../../cmd/sproozi/terminal_filter.go)).
Local and remote attachments both go through it. The filter drops each
clipboard sequence it knows:

| Sequence | Source | Default | `--allow-clipboard` |
| --- | --- | --- | --- |
| OSC 52 write | [xterm control sequences](https://invisible-island.net/xterm/ctlseqs/ctlseqs.html#h3-Operating-System-Commands) | Dropped | Passed |
| OSC 52 read (`?` before the data) | the same | Dropped | Dropped |
| OSC 5522 `type=write`, `wdata`, `walias` | [kitty clipboard protocol](https://sw.kovidgoyal.net/kitty/clipboard/) | Dropped | Passed |
| OSC 5522 `type=read` | the same | Dropped | Dropped |
| OSC 1337 `CopyToClipboard`, `EndCopy`, `Copy` | [iTerm2 proprietary escape codes](https://iterm2.com/documentation-escape-codes.html) | Dropped (only these commands; other OSC 1337 commands pass) | Passed |

Everything else passes unchanged and in order. The OSC 5522 and OSC 1337
rules were written from those documents and have not been tested against
kitty or iTerm2. iTerm2's `Copy` command is included because it writes the
pasteboard just as `CopyToClipboard` does.

How the filter reads a sequence:

- It recognises an OSC by `ESC ]` or the UTF-8 C1 control `C2 9D`, and its
  code numerically, so `052` is 52.
- Corrected 2026-12-19: it reads past control characters inside a sequence, as
  a terminal does. A terminal acts on or ignores a C0 control or DEL there and
  stays in the sequence, so `ESC NUL ] 5 NUL 2` is OSC 52. The first version
  took such a byte for the end of the introducer or code and passed the
  sequence. Only CAN, SUB and ESC leave an escape or control sequence; BEL also
  ends an OSC, but not the `ESC` before one. The same rule applies to the mode
  changes it follows for the alternate screen. The controls are held with the
  sequence, and pass or drop with it.
- An OSC that an `ESC` or `C2` interrupts while it is still undecided is
  dropped unless that byte begins ST. tmux removes a lone `ESC` from what it
  passes through to the terminal outside it (`ESC P tmux; …`), so
  `]5 ESC 2;` inside a passthrough reaches that terminal as `]52;`.
- A dropped sequence ends at BEL, ST (`ESC \` or `C2 9C`), CAN or SUB, or at
  the first byte that cannot be one of its parameters (letters, digits,
  base64, `;:?.-_`). That byte and everything after it pass. The terminal
  never sees the sequence's header, so passing its remains cannot act on the
  clipboard.
- It holds back at most 256 bytes: the introducer, the start of the
  parameters and the controls among them, until it can tell a clipboard sequence from another one and a
  write from a read. A clipboard sequence still undecided at 256 bytes is
  dropped. A dropped sequence's payload is discarded as it arrives, so its
  length costs no memory.
- A read is never passed, with or without the flag.

**The opt-in is a flag, `--allow-clipboard`,** on `attach`, `run` and `resume`,
local and remote. It is refused with `--detach` and for a task, which attach
no terminal.

**Text printed outside attach carries no control characters** (added
2026-12-19). The CLI also prints text a sandbox controls without attaching: a
task's result, the last output of an exited agent, what a stop waits for, and
errors that quote a command run in the sandbox. Every line the CLI writes for a
person goes through one writer, `plainWriter` in
[`cmd/sproozi/output.go`](../../cmd/sproozi/output.go), which replaces each
control character except newline and tab with `?`, C1 controls included. Such
text needs no terminal sequences, so none is passed and none has to be
recognised. `--json` output does not go through it, because a program needs the
text as it was. It can reach a terminal too, so the CLI escapes DEL and the C1
controls in it as `\u007f` to `\u009f`, as JSON already does the C0 controls.
The decoded text is the same.

Two values are also made plain where they enter, because they are stored or
sent on: what a stop waits for becomes a generic description unless it is
bounded printable text, and an exited agent's output loses its C1 controls as
well as the rest.

**One function restores the terminal on every exit.** `attachTerminal` runs
one restore, once, from a `defer` and on its normal return: on detach, on the
session ending, an error, a lost connection, a signal (which cancels the
context) and a panic in the attachment. Restoring always leaves raw mode. If
the session accepted the attachment, restoring first calls `resetTerminal`:

- It leaves the alternate screen only when the session's output left the
  terminal on it. The filter follows DEC private mode sequences
  (`CSI ? … h` and `l` with 47, 1047 or 1049, combined with other modes or
  split across frames, and a full reset `ESC c`). The exit uses the mode that
  entered.
- It writes the rest of the reset unconditionally, because each part is
  harmless on a terminal that never had the mode on. The reset covers
  synchronized output, focus reporting, every mouse mode and encoding,
  bracketed paste, application cursor keys and keypad, the whole kitty
  keyboard stack, `modifyOtherKeys`, the cursor, text attributes, and then a
  new line with a clear below it.
- It discards terminal input not yet read: `TCFLSH` with `TCIFLUSH` on Linux,
  `TIOCFLUSH` with `FREAD` on macOS and the BSDs, and
  `FlushConsoleInputBuffer` on Windows. A focus report or query reply that
  arrived after attach stopped reading then never reaches the user's shell.
- It writes the reset while the terminal is still raw, so a report that
  arrives before the reset takes effect is not echoed.

An attachment the session refused never drew on the terminal, so it only
leaves raw mode.

## Known sequences that pass

These sequences pass unchanged. On some terminals they act outside the screen.
They are recorded here, not filtered. An independent security review is
looking at them.

- **iTerm2 `OSC 1337 ; File=`** downloads a file to the host, or shows it
  inline ([iTerm2 escape codes](https://iterm2.com/documentation-escape-codes.html)).
- **kitty file transfer (`OSC 5113`)** sends files to and from the host. By
  default kitty asks the user first.
- **kitty remote control (`DCS @kitty-cmd`)** runs kitty commands, including
  launching programs, when `allow_remote_control` is enabled. It is off by
  default.
- **xterm user-defined keys (`DECUDK`, `DCS … |`)** redefine function keys.
  The definitions outlive the attachment, so a key pressed later in the host
  shell sends text the agent chose. Whether xterm enables this by default was
  not checked.
- **Query replies.** Device attributes, cursor position, colour queries,
  `XTVERSION`, and the window title (`CSI 21 t`) where a terminal reports it
  reach the agent while attached. A title report returns text the agent set.
  The flush on exit stops replies that are still pending from reaching the
  shell.

The evidence is in the code. The CLI writes the session's bytes to the
terminal, apart from clipboard sequences. `terminalInput` in
[`internal/session/home/terminal.go`](../../internal/session/home/terminal.go)
forwards every byte the terminal sends to the sandbox until `Ctrl-]`.
Whether each terminal acts on these sequences comes from its documentation and
was not tested.

## Alternatives

- **Filter every OSC and DCS sequence, or pass only a list of safe ones.**
  This would close the classes above too, but it would break titles,
  hyperlinks, shell integration, image protocols and whatever a harness adds
  next. The owner decided to filter clipboard writes and reads.
- **Make each untrusted value safe where it is printed.** Rejected: the result,
  the waiting text and the C1 controls were each missed that way. A new line of
  output is safe by default when the writer is the only way to the terminal.
- **Pass printed text through `terminalFilter`.** It drops only clipboard
  sequences. Text outside attach has no use for the others, which can retitle
  the window, move the cursor over earlier lines or redefine keys.
- **Filter in the sandbox's supervisor or in the local service.** Remote
  output reaches the CLI through the remote executor, not the local service.
  The supervisor runs inside the sandbox, next to the agent it would be
  guarding against. The CLI is the last trusted process before the user's
  terminal on both paths.
- **The opt-in as a profile key.** The profile is copied into every sandbox,
  and it grants no access
  ([ADR 0031](0031-user-profile-for-managed-sessions.md)). A setting there
  would be readable by the agent and would misplace a trust decision.
- **A persistent setting in `config.json`.** Rejected for now. `config.json`
  is the service's configuration, decoded strictly. It needs a service
  restart, and a remote-only user may have none. Revisit when users ask for
  a standing opt-in. A flag is cheap to reverse.
- **Let `--allow-clipboard` pass reads too.** Rejected for now. A read sends
  this machine's clipboard, which can hold secrets, to an untrusted agent,
  and no harness needs it. Revisit if a harness depends on reading the
  clipboard and terminals prompt for every read.
- **Always write `?1049l` in the reset.** xterm restores the saved cursor on
  `?1049l` even when the alternate screen is not active. The clear that
  follows could then wipe the user's screen. Following the session's own
  mode changes avoids depending on how a terminal treats that case.

## Tradeoffs and consequences

- A malformed clipboard sequence can leave some of its bytes on screen,
  because the drop ends at the first byte that cannot belong to it.
- Output can be held back by up to 256 bytes while an OSC header is
  undecided, or while only control characters follow an `ESC`. A clipboard sequence padded past that, for example with
  hundreds of leading zeros, is dropped whole.
- A short OSC that begins like a clipboard code and is cut off by another
  escape sequence, such as `ESC ] 5 ESC [ m`, loses its header.
- The filter recognises C1 controls only in UTF-8. A terminal that reads the
  single bytes `9B` and `9D` as controls can still be reached; on one, a byte
  inside ordinary UTF-8 text would also act.
- A task result or error that holds colours or progress drawing prints with
  `?` in their place.
- With `--allow-clipboard`, the agent can still set the clipboard. Users must
  read what they paste.
- Alternate-screen tracking does not follow `XTSAVE`/`XTRESTORE`
  (`CSI ? … s`/`r`) or a soft reset. After those, the reset may skip leaving
  an alternate screen that is still on, or leave one only the session knew it
  had left.
- The flush also discards anything typed between `Ctrl-]` and the reset.
- The flush on Windows, and the reset on Windows consoles, have not been
  exercised by a test. The pty tests run on Unix.

## Revisit when

- The independent security review asks for more classes to be filtered.
- A terminal adds a clipboard protocol, or starts answering clipboard reads
  by default.
- Users ask for a persistent opt-in, or a harness needs clipboard reads.
- A harness uses a terminal mode the reset does not turn off.

## Links

- Reference: [Attaching](../reference/session-commands.md#attaching),
  [the attached terminal](../reference/security-hardening.md#the-attached-terminal-is-a-path-out-of-the-sandbox).
- Code: [`cmd/sproozi/main.go`](../../cmd/sproozi/main.go) (`attachTerminal`,
  `resetTerminal`, `terminalReset`),
  [`cmd/sproozi/terminal_filter.go`](../../cmd/sproozi/terminal_filter.go),
  and `discardInput` in [`cmd/sproozi/flush_linux.go`](../../cmd/sproozi/flush_linux.go),
  [`cmd/sproozi/flush_bsd.go`](../../cmd/sproozi/flush_bsd.go) and
  [`cmd/sproozi/flush_windows.go`](../../cmd/sproozi/flush_windows.go).
- Tests: [`cmd/sproozi/attach_unix_test.go`](../../cmd/sproozi/attach_unix_test.go),
  [`cmd/sproozi/terminal_filter_test.go`](../../cmd/sproozi/terminal_filter_test.go)
  (with a model of a terminal that random sequences are checked against),
  [`cmd/sproozi/plain_output_test.go`](../../cmd/sproozi/plain_output_test.go).
