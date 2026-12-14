package tuitui

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/chenhg5/cc-connect/core"
)

func repositoryInventory(question string) bool {
	question = strings.Trim(strings.ToLower(question), " \t。.？！?!")
	switch question {
	case "列出仓库", "看下有哪些仓库", "看看有哪些仓库", "看看下面有哪些仓库", "这个工作区下都有什么", "这个工作区下都有哪些仓库", "list repositories":
		return true
	}
	return false
}

func (c *crew) inspectProject(ctx context.Context, t *crewTask, dir string) (string, error) {
	dirs := append([]string{dir}, t.Target.AdditionalRoots...)
	lines := []string{t.Target.Name + " · " + t.Target.Branch + " @ " + short(t.Target.Base, 12)}
	for _, path := range dirs {
		sha, err := crewGit(ctx, path, "rev-parse", "--short", "HEAD")
		if err != nil {
			return "", err
		}
		ref, err := crewGit(ctx, path, "symbolic-ref", "--short", "HEAD")
		if err != nil {
			ref = c.text.T(core.MsgCrewUnknown)
		}
		lines = append(lines, fmt.Sprintf("%s · %s @ %s", filepath.Base(path), ref, sha))
	}
	return strings.Join(lines, "\n"), nil
}
