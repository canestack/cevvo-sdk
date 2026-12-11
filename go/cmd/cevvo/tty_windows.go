//go:build windows

package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
	"unsafe"
)

const enableEchoInput uint32 = 0x0004

var (
	kernel32           = syscall.NewLazyDLL("kernel32.dll")
	procGetConsoleMode = kernel32.NewProc("GetConsoleMode")
	procSetConsoleMode = kernel32.NewProc("SetConsoleMode")
)

func readHiddenLine(tty *os.File, reader *bufio.Reader, stderr io.Writer, prompt string) (string, error) {
	_, _ = fmt.Fprint(stderr, prompt)
	handle := tty.Fd()
	var mode uint32
	r1, _, _ := procGetConsoleMode.Call(handle, uintptr(unsafe.Pointer(&mode)))
	if r1 != 0 {
		newMode := mode &^ enableEchoInput
		_, _, _ = procSetConsoleMode.Call(handle, uintptr(newMode))
		defer func() {
			_, _, _ = procSetConsoleMode.Call(handle, uintptr(mode))
		}()
	}
	line, err := reader.ReadString('\n')
	_, _ = fmt.Fprint(stderr, "\n")
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return strings.TrimSpace(line), nil
}
