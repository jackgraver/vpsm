package logs

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCommandLineIsValid(t *testing.T) {
	app, err := testApp(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Check(); err != nil {
		t.Error(err)
	}
}

func TestExitCodes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.log")
	os.WriteFile(path, []byte("INFO up\nERROR down\n"), 0o644)
	for _, tc := range []struct {
		args           []string
		code           int
		stdout, stderr string // what each contains; "" means empty
	}{
		{[]string{"-h"}, 0, "Usage: j-mon logs [path ...] [flags]", ""},
		{[]string{"-level", "error", path}, 0, "ERROR down\n", ""},
		{[]string{path, "--level=error"}, 0, "ERROR down\n", ""},
		{[]string{"-levle", "error", path}, 2, "", "did you mean --level?"},
		{[]string{"-level", "loud", path}, 1, "", `unknown level "loud"`},
		{[]string{"-ssh", "host", path}, 1, "", "it takes no paths"},
		{[]string{"help"}, 1, "", "help: no such file"},
	} {
		app, err := testApp(nil)
		if err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		app.Stdout, app.Stderr = &stdout, &stderr
		code := app.Run(append([]string{"logs"}, tc.args...))
		if code != tc.code || !contains(stdout.String(), tc.stdout) || !contains(stderr.String(), tc.stderr) {
			t.Errorf("%q: exit %d, stdout %q, stderr %q", tc.args, code, &stdout, &stderr)
		}
	}
}

func contains(got, want string) bool {
	return want == "" && got == "" || want != "" && strings.Contains(got, want)
}

// -print over ssh ends at the last line unless -follow was typed, though it
// is on by default.
func TestFollowOverSSHWhenPrinting(t *testing.T) {
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "ssh"), []byte("#!/bin/sh\necho \"$@\"\n"), 0o755)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	for args, want := range map[string]string{
		"-ssh vps -print":                         "vps j-mon-agent logs --since -1h\n",
		"-ssh vps -print -follow":                 "vps j-mon-agent logs --since -1h --follow\n",
		"-ssh vps -print -follow=false":           "vps j-mon-agent logs --since -1h\n",
		"-ssh vps -source a,b -source c -since x": "vps j-mon-agent logs --since x --source a,b --source c\n",
	} {
		var stdout, stderr bytes.Buffer
		if err := run(strings.Fields(args), nil, &stdout, &stderr); err != nil || stdout.String() != want {
			t.Errorf("%s: %q, %v; want %q", args, &stdout, err, want)
		}
	}
}
