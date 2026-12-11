//go:build unix

package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
)

func setTerminalEcho(tty *os.File, enabled bool) error {
	arg := "-echo"
	if enabled {
		arg = "echo"
	}
	cmd := exec.Command("stty", arg)
	cmd.Stdin = tty
	return cmd.Run()
}

func readHiddenLine(tty *os.File, reader *bufio.Reader, stderr io.Writer, prompt string) (string, error) {
	_, _ = fmt.Fprint(stderr, prompt)
	disabled := setTerminalEcho(tty, false) == nil
	restore := func() {
		if disabled {
			_ = setTerminalEcho(tty, true)
			disabled = false
		}
	}
	defer restore()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt)
	defer signal.Stop(sigCh)

	type readResult struct {
		line string
		err  error
	}
	resCh := make(chan readResult, 1)
	go func() {
		line, err := reader.ReadString('\n')
		resCh <- readResult{line: line, err: err}
	}()

	select {
	case <-sigCh:
		restore()
		_, _ = fmt.Fprint(stderr, "\n")
		return "", errors.New("Input cancelled.")
	case res := <-resCh:
		restore()
		_, _ = fmt.Fprint(stderr, "\n")
		if res.err != nil && !errors.Is(res.err, io.EOF) {
			return "", res.err
		}
		return strings.TrimSpace(res.line), nil
	}
}
