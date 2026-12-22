//go:build linux

package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/w23x0/Vox/app/desktop"
	"github.com/w23x0/Vox/transcribe"
)

// readSecret 读一行。标准输入是终端时关掉回显，读完恢复。
func readSecret(in io.Reader, out io.Writer, channel string) (string, error) {
	if f, ok := in.(*os.File); ok {
		fd := int(f.Fd())
		if old, err := unix.IoctlGetTermios(fd, unix.TCGETS); err == nil {
			silent := *old
			silent.Lflag &^= unix.ECHO
			if err := unix.IoctlSetTermios(fd, unix.TCSETS, &silent); err != nil {
				return "", err
			}
			defer func() {
				unix.IoctlSetTermios(fd, unix.TCSETS, old)
				fmt.Fprintln(out)
			}()
			fmt.Fprintf(out, "粘贴 %s 的密钥后按回车（不会显示）：", channel)
		}
	}
	line, err := bufio.NewReader(io.LimitReader(in, 4096)).ReadString('\n')
	if line = strings.TrimSpace(line); line != "" {
		return line, nil
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return "", errors.New("没有读到密钥")
}

func printStatus(w io.Writer, st desktop.State) {
	fmt.Fprintln(w, "渠道  ", len(st.Channels.List), "个")
	for _, problem := range []string{st.Channels.Error} {
		if problem != "" {
			fmt.Fprintln(w, "问题  ", problem)
		}
	}
}

func printModels(w io.Writer, st desktop.State) {
	for _, m := range st.Models {
		note := ""
		if s := m.Spec; s != nil {
			switch {
			case transcribe.CanStream(s):
				note = "  语音识别，可边说边出字"
			case s.Transcribe != nil:
				note = "  语音识别"
			case s.LiveTranslate != nil:
				note = "  实时翻译"
			}
		}
		if m.Unavailable != "" {
			note += "  " + m.Unavailable
		}
		fmt.Fprintf(w, "  %s%s\n", m.Model, note)
	}
}
