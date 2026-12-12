package testvalkey

import (
	"os"
	"path/filepath"
	"testing"
)

func TestServerSelection(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("CODIS_TEST_CODIS_SERVER", "")
	bin := filepath.Join(dir, "codis-server")
	write := func(path, script string) {
		t.Helper()
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	// 同名旧产物、不同版本、缺失的指定路径都不能回退到 PATH。
	for _, version := range []string{"Other server v=9.2.1", "Valkey server v=9.2.10", "unexpected"} {
		write(bin, "echo '"+version+"'")
		if _, err := resolveServer(bin); err == nil {
			t.Fatalf("接受了不匹配的版本 %q", version)
		}
	}
	write(bin, "test \"$1\" = --version || exit 1\necho 'Valkey server v=9.2.1 sha=test'")
	if _, err := resolveServer(filepath.Join(dir, "missing", "codis-server")); err == nil {
		t.Fatal("指定路径缺失时使用了其他路径")
	}
	want, err := filepath.EvalSymlinks(bin)
	if err != nil {
		t.Fatal(err)
	}
	if got := Server(t, bin); got != want {
		t.Fatalf("默认路径错误 %q", got)
	}
	t.Setenv("CODIS_TEST_CODIS_SERVER", bin)
	if got := Server(t, ""); got != want {
		t.Fatalf("指定路径错误 %q", got)
	}
}

func TestRejectForeignSymlinkBeforeExecution(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "other-engine")
	marker := filepath.Join(dir, "invoked")
	t.Setenv("TEST_EXEC_MARKER", marker)
	if err := os.WriteFile(target, []byte("#!/bin/sh\n: > \"$TEST_EXEC_MARKER\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "codis-server")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveServer(link); err == nil {
		t.Fatal("接受了指向其他引擎的符号链接")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("执行了非预期程序")
	}
}
