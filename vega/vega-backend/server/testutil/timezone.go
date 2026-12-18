// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package testutil

import (
	"flag"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

// RunInTimeZone 在需要时用指定 TZ 启动当前用例的独立测试进程。
// 返回 false 表示用例已在子进程执行，调用方应立即返回。
func RunInTimeZone(t *testing.T, zone string) bool {
	t.Helper()
	if os.Getenv("TZ") == zone {
		return true
	}

	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(t.Name(), "/")
	for i, part := range parts {
		parts[i] = "^" + regexp.QuoteMeta(part) + "$"
	}
	pattern := strings.Join(parts, "/")
	args := []string{"-test.run=" + pattern, "-test.count=1"}
	// 让父测试的覆盖率报告合并子进程的执行数据。
	if coverDir := flag.Lookup("test.gocoverdir"); coverDir != nil && coverDir.Value.String() != "" {
		args = append(args, "-test.gocoverdir="+coverDir.Value.String())
	}
	command := exec.CommandContext(t.Context(), executable, args...) //nolint:gosec // 子进程只运行当前测试二进制。
	command.Env = append(os.Environ(), "TZ="+zone)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("test under TZ=%q failed: %v\n%s", zone, err, output)
	}
	return false
}
