package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"charm.land/huh/v2"
	"golang.org/x/term"
)

// ui prints progress and asks questions. Outside a terminal it prints plain
// lines and never asks: every question then has to be answered by a flag.
type ui struct {
	out         io.Writer
	interactive bool
	color       bool
}

func newUI() *ui {
	in, out := term.IsTerminal(int(os.Stdin.Fd())), term.IsTerminal(int(os.Stdout.Fd()))
	dumb := os.Getenv("TERM") == "dumb"
	return &ui{out: os.Stdout, interactive: in && out && !dumb, color: out && !dumb && os.Getenv("NO_COLOR") == ""}
}

func (u *ui) paint(code, s string) string {
	if !u.color {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

func (u *ui) bold(s string) string { return u.paint("1", s) }
func (u *ui) dim(s string) string  { return u.paint("2", s) }

func (u *ui) say(format string, a ...any) { fmt.Fprintf(u.out, format+"\n", a...) }

func (u *ui) line(symbol, plain, code, name, text string) {
	if u.color {
		plain = u.paint(code, symbol)
	}
	fmt.Fprintf(u.out, "  %s %-14s %s\n", plain, name, text)
}

func (u *ui) ok(name, format string, a ...any) {
	u.line("✓", "ok  ", "32", name, fmt.Sprintf(format, a...))
}
func (u *ui) fail(name, format string, a ...any) {
	u.line("✗", "FAIL", "31", name, fmt.Sprintf(format, a...))
}
func (u *ui) warn(name, format string, a ...any) {
	u.line("!", "note", "33", name, fmt.Sprintf(format, a...))
}

// notice is for a backend that has to wait during a test.
func (u *ui) notice(text string) { u.warn("Waiting", "%s", text) }

// errStopped means the person cancelled a question.
var errStopped = errors.New("stopped; nothing more was changed")

func ask(fields ...huh.Field) error {
	err := huh.NewForm(huh.NewGroup(fields...)).WithAccessible(os.Getenv("ACCESSIBLE") != "").Run()
	if errors.Is(err, huh.ErrUserAborted) {
		return errStopped
	}
	return err
}

// confirm asks a yes/no question; outside a terminal it needs the named flag.
func (u *ui) confirm(question, detail, flag string) error {
	if !u.interactive {
		return fmt.Errorf("this needs a confirmation; add %s", flag)
	}
	yes := false
	if err := ask(huh.NewConfirm().Title(question).Description(detail).Value(&yes)); err != nil {
		return err
	}
	if !yes {
		return errStopped
	}
	return nil
}

func plural(n int, one string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %ss", n, one)
}

func indent(s string) string { return "    " + strings.ReplaceAll(s, "\n", "\n    ") }
