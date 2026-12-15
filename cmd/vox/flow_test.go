package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/w23x0/Vox/contract"
)

func issueGroup(t *testing.T, home string, run func(...string) string, scenario, a, b, c string) {
	t.Helper()
	issue := func(role, right string, args ...string) {
		t.Helper()
		all := []string{"token", "issue", "-identity", "s.id", "-session", "multi", "-rights", right}
		cred := run(append(all, args...)...)
		if err := os.WriteFile(filepath.Join(home, role+"."+right), []byte(cred), 0600); err != nil {
			t.Fatal(err)
		}
	}
	kind := "captions"
	if scenario == "text" {
		kind = "text"
	}
	issue("a", "session", "-holder", a, "-peers", b+","+c)
	up := []string{"-holder", a, "-to", b + "," + c, "-kind", kind, "-channel", "up", "-track", "speaker", "-lang", "en"}
	if scenario != "text" {
		up = append(up, "-model", "live", "-pay", scenario)
	}
	issue("a", "flow", up...)
	for role, id := range map[string]string{"b": b, "c": c} {
		issue(role, "session", "-holder", id, "-peers", a)
		issue(role, "flow", "-holder", id, "-from", a, "-kind", kind, "-channel", "down", "-track", "speaker", "-lang", "en")
	}
}

func runGroup(t *testing.T, cmd func(...string) *exec.Cmd, scenario, url string, audio []byte) {
	t.Helper()
	args := func(role string) []string {
		return []string{"-identity", role + ".id", "-url", url, "-session-file", role + ".session", "-token-file", role + ".flow"}
	}
	sending := append(args("a"), "-wait-for", "2")
	input := contract.Text("private-source")
	var a *exec.Cmd
	if scenario == "text" {
		a = cmd(append([]string{"flow"}, sending...)...)
		raw, _ := json.Marshal(input)
		a.Stdin = bytes.NewReader(append(raw, '\n'))
	} else {
		sending = append(sending, "-model", "live", "-send-voice", "-pay", scenario)
		if scenario == "delegated" {
			sending = append(sending, "-config", "local.json", "-profile", "mine")
		}
		a = cmd(append([]string{"translate"}, sending...)...)
		a.Stdin = bytes.NewReader(audio)
		if scenario == "delegated" {
			a.Env = append(a.Env, "CLIENT_SECRET=client-private-key")
		}
	}
	stderr, err := a.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	start := func(c *exec.Cmd) {
		t.Helper()
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if c.ProcessState == nil {
				_ = c.Process.Kill()
				_ = c.Wait()
			}
		})
	}
	start(a)
	var logs bytes.Buffer
	sc := bufio.NewScanner(io.TeeReader(stderr, &logs))
	if !sc.Scan() || !strings.Contains(sc.Text(), "已加入会话") {
		t.Fatalf("session: %s", logs.String())
	}
	b := cmd(append([]string{"flow"}, args("b")...)...)
	c := cmd(append([]string{"flow"}, args("c")...)...)
	var left, right, bl, cl bytes.Buffer
	b.Stdout, b.Stderr = &left, &bl
	c.Stdout, c.Stderr = &right, &cl
	start(b)
	start(c)
	for sc.Scan() {
	}
	aerr := a.Wait()
	berr := b.Wait()
	cerr := c.Wait()
	if aerr != nil || berr != nil || cerr != nil {
		t.Fatalf("sender %v %s, b %v %s, c %v %s", aerr, logs.String(), berr, bl.String(), cerr, cl.String())
	}
	if !bytes.Equal(left.Bytes(), right.Bytes()) {
		t.Fatal("listeners received different content")
	}
	for _, log := range []*bytes.Buffer{&logs, &bl, &cl} {
		if !strings.Contains(log.String(), "协商通过") || strings.Contains(log.String(), "vt1.") || strings.Contains(log.String(), "private-") {
			t.Fatal("unexpected client diagnostics")
		}
	}
	d := json.NewDecoder(&left)
	var f contract.Frame
	if scenario == "text" {
		if err := d.Decode(&f); err != nil || !reflect.DeepEqual(f, input) {
			t.Fatal("text delivery", err)
		}
	} else {
		var id string
		for _, final := range []bool{false, true} {
			var cap contract.Caption
			if d.Decode(&f) != nil || f.Kind != contract.KindText || f.Codec != contract.CodecCaption || json.Unmarshal(f.Data, &cap) != nil ||
				cap.Role != contract.CaptionTarget || cap.ID == "" || id != "" && id != cap.ID || cap.Final != final {
				t.Fatal("caption sequence", final)
			}
			id = cap.ID
		}
	}
	if d.Decode(new(any)) != io.EOF {
		t.Fatal("extra output")
	}
}
