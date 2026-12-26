package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The action runs as it would on GitHub, with a program in the place of gh that
// only writes down what it is asked to do.
func TestAction(t *testing.T) {
	for _, tool := range []string{"bash", "git"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip("needs", tool)
		}
	}
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{"bin/gh": "#!/bin/sh\necho \"$@\" >> \"$GH_LOG\"\ncase \"$*\" in *--paginate*) echo \"$GH_KNOWN\";; esac\n"}
	for name, content := range shop {
		if !strings.HasPrefix(name, "db/0003") {
			files[name] = content
		}
	}
	project(t, files)
	if err := os.Chmod("bin/gh", 0o755); err != nil {
		t.Fatal(err)
	}
	here, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	shell := func(env []string, command ...string) (string, error) {
		cmd := exec.Command(command[0], command[1:]...)
		cmd.Env = append(os.Environ(), env...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	// The branch main has the first migration, and the pull request adds another.
	if out, err := shell(nil, "bash", "-ec", `git init -q -b main . && git config user.name t && git config user.email t@example.com && git config commit.gpgsign false
		git add db/0001* && git commit -qm one && git clone -q --bare . origin.git && git remote add origin "$PWD/origin.git"`); err != nil {
		t.Skipf("git: %v\n%s", err, out)
	}
	for known, want := range map[string]string{
		"":   "--method POST repos/me/shop/issues/7/comments",
		"42": "--method PATCH repos/me/shop/issues/comments/42",
	} {
		log, summary := filepath.Join(here, "gh"+known+".log"), filepath.Join(here, "summary"+known+".md")
		out, err := shell([]string{
			"GITHUB_ACTION_PATH=" + root, "GITHUB_BASE_REF=main", "GITHUB_REPOSITORY=me/shop", "GITHUB_STEP_SUMMARY=" + summary,
			"DRYDOCK_PATH=db", "DRYDOCK_COMMENT=true", "DRYDOCK_PULL_REQUEST=7", "DRYDOCK_FAIL_ON=warning",
			"GH_LOG=" + log, "GH_KNOWN=" + known, "PATH=" + filepath.Join(here, "bin") + ":" + os.Getenv("PATH"),
		}, "bash", filepath.Join(root, "scripts/action.sh"))
		var exit *exec.ExitError
		if !asExit(err, &exit) || exit.ExitCode() != exitFindings || !strings.Contains(out, "0002_index") || strings.Contains(out, "0001_shop") {
			t.Errorf("got %v\n%s", err, out)
		}
		if text, _ := os.ReadFile(summary); !strings.Contains(string(text), "`0002_index`") {
			t.Errorf("the summary is %q", text)
		}
		if text, _ := os.ReadFile(log); !strings.Contains(string(text), want) {
			t.Errorf("gh was asked for\n%s\nwant %s", text, want)
		}
	}
}

func asExit(err error, exit **exec.ExitError) bool {
	e, ok := err.(*exec.ExitError)
	*exit = e
	return ok
}
