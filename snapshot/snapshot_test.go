package snapshot

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chenyiwen/p37/internal/hash"
	"github.com/chenyiwen/p37/internal/mountmgr"
	"github.com/chenyiwen/p37/internal/repo"
	"github.com/chenyiwen/p37/internal/workspace"
)

func writeFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func newTestRepo(t *testing.T) (*repo.Repo, string) {
	t.Helper()
	root := t.TempDir()
	r, err := repo.Init(root, repo.Options{Materialize: mountmgr.ModeCopy})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r, root
}

func importFiles(t *testing.T, r *repo.Repo, files map[string]string) {
	t.Helper()
	src := t.TempDir()
	for rel, content := range files {
		writeFile(t, filepath.Join(src, rel), content)
	}
	if _, err := r.Import(src); err != nil {
		t.Fatal(err)
	}
}

func TestSnapshotPushDeltaAndRestore(t *testing.T) {
	r, root := newTestRepo(t)
	importFiles(t, r, map[string]string{
		"a.txt":    "hello\n",
		"sub/b.go": "package b\n",
	})
	// 一条非默认 line + 活跃工作区（含未落地改动）。
	if _, err := r.CreateLine("agent/session/s1", "main", false); err != nil {
		t.Fatal(err)
	}
	w, err := r.WS.Open(workspace.OpenRequest{Parent: "line:agent/session/s1", Name: "agent-s1", TaskDesc: "edit"})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(r.WS.Dir(w.ID), "unlanded.txt"), "keep me\n")
	if err := r.WS.Sync(w.ID); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(r.WS.Dir(w.ID), "unlanded.txt"), "keep me too\n")
	writeFile(t, filepath.Join(root, ".p37", "config.toml"), "[events]\nunix_socket = \"/srv/repos/.p36/p37-events.sock\"\n")
	writeFile(t, filepath.Join(root, ".p37", "repo.json"), `{"id":"repo_test","name":"vol1"}`)
	writeFile(t, filepath.Join(root, ".p37ignore"), "node_modules/\n")

	cfg := Config{Backend: "dir", Dir: t.TempDir(), Prefix: "vol1"}
	ctx := context.Background()
	p1, err := Push(ctx, root, cfg)
	if err != nil {
		t.Fatalf("Push1: %v", err)
	}
	if !p1.Durable || !p1.Checkpoint || len(p1.Packages) != 1 || p1.Workspaces != 1 {
		t.Fatalf("push1 = %+v", p1)
	}
	firstBytes := p1.Bytes
	if firstBytes <= 0 {
		t.Fatalf("first push bytes=%d", firstBytes)
	}

	// 修改工作区再推送：只应有很小的增量包。
	writeFile(t, filepath.Join(r.WS.Dir(w.ID), "unlanded.txt"), "keep me too\nchanged line\n")
	// 再在默认 line 产生一个新版本，覆盖多 line 增量路径。
	w2, err := r.WS.Open(workspace.OpenRequest{Parent: "line:main", Name: "main-ws", TaskDesc: "main edit"})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(r.WS.Dir(w2.ID), "a.txt"), "hello changed\n")
	if err := r.WS.Sync(w2.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Land(w2.ID); err != nil {
		t.Fatal(err)
	}
	p2, err := Push(ctx, root, cfg)
	if err != nil {
		t.Fatalf("Push2: %v", err)
	}
	if p2.Checkpoint {
		t.Fatalf("second push should be delta: %+v", p2)
	}
	if p2.Bytes >= firstBytes {
		t.Fatalf("delta bytes=%d should be < checkpoint bytes=%d", p2.Bytes, firstBytes)
	}

	// 空目录恢复：line、版本文件、工作区未落地内容都要恢复。
	defOrig, _ := r.DB.DefaultLine()
	wantHead, herr := r.DB.LineHead(defOrig)
	if herr != nil || wantHead.IsZero() {
		t.Fatalf("original default head = %v, %v", wantHead, herr)
	}
	restoreRoot := t.TempDir()
	res, err := Restore(ctx, restoreRoot, cfg)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if res.Workspaces != 1 || res.WorkspaceOK != 1 {
		t.Fatalf("restore = %+v", res)
	}
	rr, err := repo.Open(restoreRoot, repo.Options{Materialize: mountmgr.ModeCopy})
	if err != nil {
		t.Fatalf("open restored: %v", err)
	}
	defer func() { _ = rr.Close() }()
	lines, err := rr.Lines()
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, l := range lines {
		names[l.Name] = true
	}
	if !names["main"] || !names["agent/session/s1"] {
		t.Fatalf("restored lines = %v", names)
	}
	wss, err := rr.WS.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(wss) != 1 || wss[0].Name != "agent-s1" {
		t.Fatalf("restored workspaces = %+v", wss)
	}
	got := readFile(t, filepath.Join(rr.WS.Dir(wss[0].ID), "unlanded.txt"))
	if got != "keep me too\nchanged line\n" {
		t.Fatalf("restored unlanded = %q", got)
	}
	// 默认 line 应恢复为远端最新 head（不能停留在空仓库 init 版本）。
	def, _ := rr.DB.DefaultLine()
	head, err := rr.DB.LineHead(def)
	if err != nil || head.IsZero() {
		t.Fatalf("restored head=%v err=%v", head, err)
	}
	if head != wantHead {
		t.Fatalf("restored default head=%s want %s", head, wantHead)
	}
	if _, err := rr.DB.GetVersion(head); err != nil {
		t.Fatalf("restored head version missing: %v", err)
	}
	if st, serr := rr.Status(); serr != nil || st.VersionCount < 2 {
		t.Fatalf("restored version count=%d err=%v", st.VersionCount, serr)
	}
	if _, ok, herr := rr.Head(); herr != nil || !ok || head.String() == "" {
		t.Fatalf("restored repo head missing: %v", herr)
	}
	curHead, ok, _ := rr.Head()
	if !ok || curHead != wantHead {
		t.Fatalf("restored repo mainline=%s want %s", curHead, wantHead)
	}
	// 控制文件（平台注入的配置、身份锚、忽略规则）必须原样恢复。
	if got := readFile(t, filepath.Join(restoreRoot, ".p37", "config.toml")); !strings.Contains(got, "p37-events.sock") {
		t.Fatalf("restored config.toml = %q", got)
	}
	if got := readFile(t, filepath.Join(restoreRoot, ".p37", "repo.json")); !strings.Contains(got, "repo_test") {
		t.Fatalf("restored repo.json = %q", got)
	}
	if got := readFile(t, filepath.Join(restoreRoot, ".p37ignore")); got != "node_modules/\n" {
		t.Fatalf("restored .p37ignore = %q", got)
	}
	// 恢复后还能继续创建版本。
	if _, err := rr.CreateLine("agent/session/s2", "main", false); err != nil {
		t.Fatalf("create line after restore: %v", err)
	}
	_ = hash.ID{}
}

func TestSnapshotPruneAndCheckpointRestore(t *testing.T) {
	r, root := newTestRepo(t)
	importFiles(t, r, map[string]string{"big.bin": strings.Repeat("abc123", 20000)})
	w, err := r.WS.Open(workspace.OpenRequest{Parent: "line:main", Name: "ws1", TaskDesc: "t"})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(r.WS.Dir(w.ID), "note.txt"), "v1\n")
	if err := r.WS.Sync(w.ID); err != nil {
		t.Fatal(err)
	}
	remoteDir := t.TempDir()
	cfg := Config{Backend: "dir", Dir: remoteDir, Prefix: "vol-prune", Prune: true}
	ctx := context.Background()
	p1, err := Push(ctx, root, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !p1.Checkpoint {
		t.Fatalf("first push should be checkpoint: %+v", p1)
	}
	// 小改动 delta
	writeFile(t, filepath.Join(r.WS.Dir(w.ID), "note.txt"), "v2\n")
	p2, err := Push(ctx, root, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if p2.Checkpoint {
		t.Fatalf("second push should be delta: %+v", p2)
	}
	// 强制 checkpoint 压缩历史
	cfgFull := cfg
	cfgFull.Full = true
	p3, err := Push(ctx, root, cfgFull)
	if err != nil {
		t.Fatal(err)
	}
	if !p3.Checkpoint {
		t.Fatalf("full push should be checkpoint: %+v", p3)
	}
	// 再推一个 delta；prune 后应只剩最新 checkpoint + 这个 delta
	writeFile(t, filepath.Join(r.WS.Dir(w.ID), "note.txt"), "v3\n")
	p4, err := Push(ctx, root, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if p4.Checkpoint {
		t.Fatalf("fourth push should be delta: %+v", p4)
	}
	entries, err := os.ReadDir(filepath.Join(remoteDir, "vol-prune", "packages"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("after prune packages=%d want 2: %v", len(entries), entries)
	}
	// 从空目录恢复最新 checkpoint + delta
	restoreRoot := t.TempDir()
	res, err := Restore(ctx, restoreRoot, Config{Backend: "dir", Dir: remoteDir, Prefix: "vol-prune"})
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if res.Packages != 2 || res.Workspaces != 1 || res.WorkspaceOK != 1 {
		t.Fatalf("restore = %+v", res)
	}
	rr, err := repo.Open(restoreRoot, repo.Options{Materialize: mountmgr.ModeCopy})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rr.Close() }()
	wss, err := rr.WS.List()
	if err != nil || len(wss) != 1 {
		t.Fatalf("workspaces=%v err=%v", wss, err)
	}
	if got := readFile(t, filepath.Join(rr.WS.Dir(wss[0].ID), "note.txt")); got != "v3\n" {
		t.Fatalf("note=%q", got)
	}
	if got := readFile(t, filepath.Join(rr.WS.Dir(wss[0].ID), "big.bin")); got != strings.Repeat("abc123", 20000) {
		t.Fatalf("big.bin mismatch len=%d", len(got))
	}
}

func TestSnapshotManyPushesOrdering(t *testing.T) {
	r, root := newTestRepo(t)
	importFiles(t, r, map[string]string{"base.txt": "base\n"})
	w, err := r.WS.Open(workspace.OpenRequest{Parent: "line:main", Name: "ws", TaskDesc: "t"})
	if err != nil {
		t.Fatal(err)
	}
	remoteDir := t.TempDir()
	cfg := Config{Backend: "dir", Dir: remoteDir, Prefix: "vol-fast"}
	ctx := context.Background()
	if _, err := Push(ctx, root, cfg); err != nil {
		t.Fatal(err)
	}
	// 同一毫秒内连续推送多个增量，验证 CreatedTS 严格递增、恢复取最新工作区。
	for i := 0; i < 10; i++ {
		writeFile(t, filepath.Join(r.WS.Dir(w.ID), "counter.txt"), fmt.Sprintf("%d\n", i))
		if _, err := Push(ctx, root, cfg); err != nil {
			t.Fatalf("push %d: %v", i, err)
		}
	}
	restoreRoot := t.TempDir()
	if _, err := Restore(ctx, restoreRoot, cfg); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	rr, err := repo.Open(restoreRoot, repo.Options{Materialize: mountmgr.ModeCopy})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rr.Close() }()
	wss, err := rr.WS.List()
	if err != nil || len(wss) != 1 {
		t.Fatalf("workspaces=%v err=%v", wss, err)
	}
	if got := readFile(t, filepath.Join(rr.WS.Dir(wss[0].ID), "counter.txt")); got != "9\n" {
		t.Fatalf("counter=%q", got)
	}
}
