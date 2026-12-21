// Package snapshot 提供应用卷级的内容寻址快照：把仓库的全部 line/版本对象、
// 活跃工作区当前树以及必要元数据增量同步到对象存储，并可在空目录上完整恢复。
//
// 该包是通用能力，不包含任何平台专属配置或密钥；远端地址与临时凭证由调用方
// 通过 Config 注入（S3 凭证也可走 P37_S3_* 环境变量）。
package snapshot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/chenyiwen/p37/internal/capture"
	"github.com/chenyiwen/p37/internal/config"
	"github.com/chenyiwen/p37/internal/hash"
	"github.com/chenyiwen/p37/internal/meta"
	"github.com/chenyiwen/p37/internal/mountmgr"
	"github.com/chenyiwen/p37/internal/remotesync"
	"github.com/chenyiwen/p37/internal/repo"
)

// Config 描述快照远端与行为。
type Config struct {
	// Backend: ""/"s3" 或 "dir"（本地目录，用于测试/演练）。
	Backend      string
	Endpoint     string
	Region       string
	Bucket       string
	Prefix       string
	PathStyle    bool
	AccessKey    string
	SecretKey    string
	SessionToken string
	Dir          string
	// Full 为 true 时强制上传完整 checkpoint（用于压缩历史增量包）。
	Full bool
	// Prune 为 true 时推送后回收远端更早的包（保留最新 checkpoint + delta）。
	Prune bool
}

// PushResult 是一次快照推送的结果。
type PushResult struct {
	Durable     bool     `json:"durable"`
	Head        string   `json:"head"`
	Generation  int64    `json:"generation"`
	Prefix      string   `json:"prefix"`
	Packages    []string `json:"packages"`
	Bytes       int64    `json:"bytes"`
	Objects     int      `json:"objects"`
	Workspaces  int      `json:"workspaces"`
	Checkpoint  bool     `json:"checkpoint"`
	PackageKind string   `json:"package_kind,omitempty"`
	TotalBytes  int64    `json:"total_bytes,omitempty"`
}

// RestoreResult 是一次快照恢复的结果。
type RestoreResult struct {
	Head        string `json:"head"`
	Packages    int    `json:"packages"`
	Objects     int    `json:"objects"`
	Workspaces  int    `json:"workspaces"`
	WorkspaceOK int    `json:"workspaces_materialized"`
}

func newRemote(ctx context.Context, cfg Config) (remotesync.Remote, error) {
	backend := strings.ToLower(strings.TrimSpace(cfg.Backend))
	prefix := strings.Trim(cfg.Prefix, "/")
	switch backend {
	case "dir":
		dir := strings.TrimSpace(cfg.Dir)
		if dir == "" {
			return nil, errors.New("snapshot: dir backend requires dir")
		}
		if prefix != "" {
			dir = filepath.Join(dir, filepath.FromSlash(prefix))
		}
		return remotesync.NewDirRemote(dir)
	case "", "s3":
		c := remotesync.S3ConfigFromEnv(remotesync.S3Config{
			Endpoint: cfg.Endpoint, Region: cfg.Region, Bucket: cfg.Bucket,
			Prefix: prefix, PathStyle: cfg.PathStyle,
			AccessKey: cfg.AccessKey, SecretKey: cfg.SecretKey, SessionToken: cfg.SessionToken,
		})
		if c.AccessKey == "" || c.SecretKey == "" {
			return nil, fmt.Errorf("snapshot: 缺少 S3 凭证（%s / %s）", remotesync.EnvAccessKey, remotesync.EnvSecretKey)
		}
		return remotesync.NewS3Remote(ctx, c)
	default:
		return nil, fmt.Errorf("snapshot: 未知 backend %q", cfg.Backend)
	}
}

// Push 采集当前仓库的全部 line/版本与活跃工作区树，生成增量（或全量）快照包并
// 推送到远端。成功返回 durable=true；失败时远端 ref 不变。
func Push(ctx context.Context, repoRoot string, cfg Config) (*PushResult, error) {
	repoRoot = filepath.Clean(strings.TrimSpace(repoRoot))
	if repoRoot == "" || repoRoot == "." {
		return nil, errors.New("snapshot: repo root is required")
	}
	rcfg, err := config.Load(repoRoot)
	if err != nil {
		return nil, err
	}
	ropt := rcfg.RepoOptions()
	r, err := repo.Open(repoRoot, ropt)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()

	workspaces, treeIDs, err := captureWorkspaces(r)
	if err != nil {
		return nil, err
	}
	repoFiles, err := captureRepoFiles(repoRoot)
	if err != nil {
		return nil, err
	}
	if err := r.Store.Flush(); err != nil {
		return nil, err
	}
	remote, err := newRemote(ctx, cfg)
	if err != nil {
		return nil, err
	}
	// 快照是应用卷归档热路径：CAS 对象本身已压缩，整包再按 zstd 9 重压会让
	// 数百 MB 应用卷归档耗时数分钟并触及宿主 10 分钟超时；限制在 3 级兼顾体积与速度。
	syncOpt := rcfg.RemoteOptions()
	if syncOpt.CompressLevel > 3 {
		syncOpt.CompressLevel = 3
	}
	// 应用卷快照分片控制在 256MB 原始对象以内：恢复端整片解压需要成倍内存，
	// 过大的单片会在宿主上造成不必要的内存峰值。
	if syncOpt.MaxPackageBytes <= 0 || syncOpt.MaxPackageBytes > 256<<20 {
		syncOpt.MaxPackageBytes = 256 << 20
	}
	m, err := remotesync.PrepareSnapshot(ctx, r, remote, syncOpt, true, cfg.Full, workspaces, treeIDs, repoFiles, captureRepoOwner(repoRoot))
	if err != nil && !errors.Is(err, remotesync.ErrUpToDate) && !errors.Is(err, remotesync.ErrNothingToPackage) {
		return nil, err
	}
	refMeta := remotesync.Ref{
		RemotePrefix:   strings.Trim(cfg.Prefix, "/"),
		RepoName:       filepath.Base(repoRoot),
		WorkspaceTrees: treeStrings(treeIDs),
	}
	var pushIDs []string
	if m != nil {
		pushIDs = []string{m.ID}
	}
	pr, err := remotesync.PushRef(ctx, r, remote, pushIDs, refMeta)
	if err != nil && !errors.Is(err, remotesync.ErrUpToDate) {
		return nil, err
	}
	if m != nil {
		// 清理之前失败遗留的未上传本地暂存包，避免 outbox/数据库无限累积。
		if rows, lerr := r.DB.ListPackages(); lerr == nil {
			for _, row := range rows {
				if row.Uploaded || row.ID == m.ID {
					continue
				}
				if row.LocalPath != "" {
					_ = os.RemoveAll(row.LocalPath)
				}
				_ = r.DB.DeletePackage(row.ID)
			}
		}
	}
	ref, rerr := remote.GetRef(ctx)
	if rerr != nil {
		return nil, rerr
	}
	if cfg.Prune {
		// 回收失败不影响本次快照的 durable 语义；保留旧包更安全。
		_, _, _ = remotesync.PruneRemote(ctx, remote)
	}
	out := &PushResult{
		Durable: true, Head: ref.Head, Generation: ref.Generation,
		Prefix: strings.Trim(cfg.Prefix, "/"), Workspaces: len(workspaces),
	}
	if m != nil {
		out.Checkpoint = m.Kind == "checkpoint"
		out.PackageKind = m.Kind
		out.Objects = m.ObjectCount
		out.TotalBytes = m.ClosureBytes
	}
	if pr != nil {
		out.Packages = append([]string{}, pr.Uploaded...)
		out.Bytes = pr.Bytes
	}
	return out, nil
}

// Restore 从远端快照恢复仓库到 repoRoot（空目录或只有初始化空仓库）。
// 恢复版本/血缘/line、全部对象以及工作区元数据，并按原物化模式准备目录。
func Restore(ctx context.Context, repoRoot string, cfg Config) (*RestoreResult, error) {
	repoRoot = filepath.Clean(strings.TrimSpace(repoRoot))
	if repoRoot == "" || repoRoot == "." {
		return nil, errors.New("snapshot: repo root is required")
	}
	if err := os.MkdirAll(repoRoot, 0o755); err != nil {
		return nil, err
	}
	rcfg, err := config.Load(repoRoot)
	if err != nil {
		return nil, err
	}
	ropt := rcfg.RepoOptions()
	if _, serr := os.Stat(filepath.Join(repoRoot, ".p37", "p37.db")); errors.Is(serr, os.ErrNotExist) {
		r0, ierr := repo.Init(repoRoot, ropt)
		if ierr != nil {
			return nil, ierr
		}
		_ = r0.Close()
	}
	r, err := repo.Open(repoRoot, ropt)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()

	remote, err := newRemote(ctx, cfg)
	if err != nil {
		return nil, err
	}
	ref, err := remote.GetRef(ctx)
	if err != nil {
		if errors.Is(err, remotesync.ErrNoRef) {
			return nil, errors.New("snapshot: 远端没有 refs/lines.json")
		}
		return nil, err
	}
	ids, err := remote.ListPackages(ctx)
	if err != nil {
		return nil, err
	}
	manifests := make([]*remotesync.Manifest, 0, len(ids))
	for _, id := range ids {
		m, merr := remote.GetManifest(ctx, id)
		if merr != nil {
			return nil, merr
		}
		manifests = append(manifests, m)
	}
	sort.Slice(manifests, func(i, j int) bool {
		if manifests[i].CreatedTS != manifests[j].CreatedTS {
			return manifests[i].CreatedTS < manifests[j].CreatedTS
		}
		return manifests[i].ID < manifests[j].ID
	})
	var (
		latestMeta *remotesync.PackageMeta
		imported   int
		objects    int
	)
	for _, m := range manifests {
		tmp, terr := os.MkdirTemp("", "p37snapshot-")
		if terr != nil {
			return nil, terr
		}
		_, imp, ierr := func() (*remotesync.Manifest, int, error) {
			if _, gerr := remote.GetPackage(ctx, m.ID, tmp); gerr != nil {
				return nil, 0, gerr
			}
			pm, rerr := remotesync.ReadMeta(tmp)
			if rerr != nil {
				return nil, 0, rerr
			}
			_, n, derr := remotesync.ImportDir(r, tmp)
			if derr != nil {
				return nil, 0, derr
			}
			latestMeta = pm
			return m, n, nil
		}()
		_ = os.RemoveAll(tmp)
		if ierr != nil {
			return nil, fmt.Errorf("snapshot: apply package %s: %w", m.ID, ierr)
		}
		imported++
		objects += imp
	}
	if _, err := remotesync.ApplyLineRefs(r, ref); err != nil {
		return nil, err
	}
	if err := restoreSnapshotLines(r, ref); err != nil {
		return nil, err
	}
	out := &RestoreResult{Head: ref.Head, Packages: imported, Objects: objects}
	if latestMeta != nil {
		if err := restoreRepoFiles(repoRoot, latestMeta.RepoFiles); err != nil {
			return nil, err
		}
	}
	if latestMeta != nil && latestMeta.WorkspaceSnapshot {
		list := make([]meta.Workspace, 0, len(latestMeta.Workspaces))
		for _, mw := range latestMeta.Workspaces {
			treeID, perr := hash.Parse(mw.Tree)
			if perr != nil {
				return nil, fmt.Errorf("snapshot: workspace %s tree 非法: %w", mw.ID, perr)
			}
			baseVersion, _ := hash.Parse(mw.BaseVersion)
			mode := strings.TrimSpace(mw.Materialize)
			if mode == "" {
				mode = string(mountmgr.ModeCopy)
			}
			state := strings.TrimSpace(mw.State)
			if state == "" || state == meta.StateConflicted || state == meta.StateRebasing || state == meta.StateIntegrating {
				state = meta.StateActive
			}
			list = append(list, meta.Workspace{
				ID: mw.ID, Name: mw.Name, ParentKind: mw.ParentKind, ParentID: mw.ParentID,
				BaseTree: treeID, BaseVersion: baseVersion, BaseLine: mw.BaseLine,
				TaskDesc: mw.TaskDesc, State: state, Materialize: mode, Mounted: false,
				Hidden: mw.Hidden, Kind: mw.Kind, LandedTS: mw.LandedTS,
				CreatedTS: mw.CreatedTS, UpdatedTS: mw.UpdatedTS,
			})
		}
		if err := r.DB.ReplaceWorkspaces(list); err != nil {
			return nil, err
		}
		now := time.Now().UnixMilli()
		for i := range list {
			w := &list[i]
			if w.Materialize == string(mountmgr.ModeOverlay) {
				// 恢复 overlay 工作区：保留原模式，但把快照树作为 lower 基准，
				// 创建空 upper 让 guest 内 daemon 启动时 RemountAll 直接挂载。
				wsMeta := filepath.Join(repoRoot, ".p37", "overlay", "ws", w.ID)
				for _, d := range []string{filepath.Join(wsMeta, "upper"), filepath.Join(wsMeta, "work"), r.MM.WorkspaceDir(w.ID)} {
					if err := os.MkdirAll(d, 0o700); err != nil {
						return nil, err
					}
				}
				if err := r.DB.UpdateWorkspaceMount(w.ID, string(mountmgr.ModeOverlay), false, now, 0); err != nil {
					return nil, err
				}
				out.WorkspaceOK++
				continue
			}
			actual, oerr := r.MM.Open(w.ID, w.BaseTree, r.Store, mountmgr.ModeCopy)
			if oerr != nil {
				return nil, fmt.Errorf("snapshot: materialize workspace %s: %w", w.ID, oerr)
			}
			if err := r.DB.UpdateWorkspaceMount(w.ID, string(actual), false, now, now); err != nil {
				return nil, err
			}
			out.WorkspaceOK++
		}
		out.Workspaces = len(list)
	}
	if latestMeta != nil {
		for _, rel := range []string{".p37", ".p37/tmp"} {
			_ = os.Chmod(filepath.Join(repoRoot, filepath.FromSlash(rel)), 0o700)
		}
		if err := restoreRepoOwner(repoRoot, latestMeta.RepoOwner); err != nil {
			return nil, fmt.Errorf("snapshot: 恢复属主失败: %w", err)
		}
	}
	return out, nil
}

// restoreSnapshotLines 以远端 ref 为准恢复 line 表。
//
// 空目录 restore 时 repo.Init 会先创建一条指向全新 p37-init 版本的默认 line，
// 它与远端历史没有祖先关系，ApplyLineRefs 会按“分叉”跳过默认 line。这里显式
// 把默认 line 推进到 ref.Head（AdvanceHead 允许替换空的 init 版本并顺带修正
// repo.version_count），再把其余命名 line 的 head/protected 强制对齐 ref。
func restoreSnapshotLines(r *repo.Repo, ref remotesync.Ref) error {
	def := strings.TrimSpace(ref.DefaultLine)
	if def == "" {
		def, _ = r.DB.DefaultLine()
	}
	if def == "" {
		def = "main"
	}
	if headStr := strings.TrimSpace(ref.Head); headStr != "" {
		target, err := hash.Parse(headStr)
		if err != nil {
			return fmt.Errorf("snapshot: default head 非法: %w", err)
		}
		if !target.IsZero() {
			if _, verr := r.DB.GetVersion(target); verr != nil {
				return fmt.Errorf("snapshot: default head %s 不在本地: %w", target, verr)
			}
			if l, lerr := r.DB.GetLine(def); lerr == nil && l.DeletedTS == 0 {
				_ = r.DB.SetDefaultLine(def)
			}
			curHead, _ := r.DB.LineHead(def)
			epoch := uint64(0)
			if v, verr := r.DB.GetVersion(target); verr == nil {
				epoch = v.Epoch
			}
			if curHead != target {
				if err := r.AdvanceHead(target, epoch); err != nil {
					return err
				}
			} else if chain, cerr := r.DB.VersionChain(target); cerr == nil {
				// head 已经对齐时也修正 repo.version_count（例如恢复进已有空仓库）。
				_ = r.DB.SetMainlineHead(target, int64(len(chain)), epoch)
			}
		}
	}
	now := meta.NowMS()
	for name, lr := range ref.Lines {
		if lr.DeletedTS != 0 || strings.TrimSpace(name) == "" {
			continue
		}
		head, err := hash.Parse(lr.Head)
		if err != nil || head.IsZero() {
			if err != nil {
				return fmt.Errorf("snapshot: line %s head 非法: %w", name, err)
			}
			continue
		}
		if _, verr := r.DB.GetVersion(head); verr != nil {
			return fmt.Errorf("snapshot: line %s head %s 不在本地: %w", name, head, verr)
		}
		cur, gerr := r.DB.GetLine(name)
		if gerr != nil {
			from, _ := hash.Parse(lr.CreatedFrom)
			if from.IsZero() {
				from = head
			}
			if _, verr := r.DB.GetVersion(from); verr != nil {
				from = head
			}
			if err := r.DB.CreateLine(name, head, from, lr.Protected, now); err != nil {
				return err
			}
			continue
		}
		if cur.Head != head {
			if err := r.DB.SetLineHead(name, head, now); err != nil {
				return err
			}
		}
		if cur.Protected != lr.Protected {
			_ = r.DB.SetLineProtected(name, lr.Protected, now)
		}
	}
	if l, lerr := r.DB.GetLine(def); lerr == nil && l.DeletedTS == 0 {
		_ = r.DB.SetDefaultLine(def)
	}
	return nil
}

// repoControlFiles 是随快照保存的仓库根控制文件白名单。
// 恢复时只写回这些文件，避免远端元数据携带任意路径。
var repoControlFiles = []string{
	".p37/config.toml",
	".p37/repo.json",
	".p37/init.json",
	".p37ignore",
}

func captureRepoFiles(root string) (map[string]string, error) {
	out := map[string]string{}
	for _, rel := range repoControlFiles {
		p := filepath.Join(root, filepath.FromSlash(rel))
		b, err := os.ReadFile(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("snapshot: 读取控制文件 %s: %w", rel, err)
		}
		if len(b) > 1<<20 {
			return nil, fmt.Errorf("snapshot: 控制文件 %s 过大（%d 字节）", rel, len(b))
		}
		out[rel] = string(b)
	}
	return out, nil
}

func restoreRepoFiles(root string, files map[string]string) error {
	allowed := make(map[string]bool, len(repoControlFiles))
	for _, rel := range repoControlFiles {
		allowed[rel] = true
	}
	for rel, content := range files {
		if !allowed[rel] {
			continue
		}
		target := filepath.Join(root, filepath.FromSlash(rel))
		dirMode := os.FileMode(0o755)
		fileMode := os.FileMode(0o644)
		if strings.HasPrefix(rel, ".p37/") {
			dirMode = 0o700
			fileMode = 0o600
		}
		if err := os.MkdirAll(filepath.Dir(target), dirMode); err != nil {
			return err
		}
		if err := os.WriteFile(target, []byte(content), fileMode); err != nil {
			return fmt.Errorf("snapshot: 恢复控制文件 %s: %w", rel, err)
		}
	}
	return nil
}

// captureWorkspaces 把每个活跃工作区的当前磁盘内容采集为 CAS 树。
func captureWorkspaces(r *repo.Repo) ([]remotesync.MetaWorkspace, []hash.ID, error) {
	all, err := r.DB.ListWorkspaces()
	if err != nil {
		return nil, nil, err
	}
	var (
		metas   []remotesync.MetaWorkspace
		treeIDs []hash.ID
		mounted []string
	)
	defer func() {
		for _, id := range mounted {
			_ = r.MM.Unmount(id)
		}
	}()
	for i := range all {
		w := &all[i]
		if w.LandedTS != 0 {
			continue
		}
		switch w.State {
		case meta.StateActive, meta.StateConflicted, meta.StateRebasing:
		default:
			continue
		}
		if w.Hidden || w.Kind == "merge" {
			continue
		}
		dir := r.MM.WorkspaceDir(w.ID)
		if w.Materialize == string(mountmgr.ModeOverlay) && !r.MM.IsMounted(w.ID) {
			if !r.MM.HasUpper(w.ID) {
				return nil, nil, fmt.Errorf("snapshot: workspace %s upper 丢失", w.ID)
			}
			if err := r.MM.Remount(w.ID, w.BaseTree, r.Store); err != nil {
				return nil, nil, fmt.Errorf("snapshot: remount workspace %s: %w", w.ID, err)
			}
			mounted = append(mounted, w.ID)
		}
		st, serr := os.Stat(dir)
		if serr != nil || !st.IsDir() {
			return nil, nil, fmt.Errorf("snapshot: workspace %s 目录不可用: %w", w.ID, serr)
		}
		copt := r.CaptureOpt
		copt.ForceHash = true
		copt.MaterializedNS = 0
		tr, berr := capture.Build(w.ID, dir, r.Ignore, r.Store, r.DB.StatCache(),
			capture.InodeReliable(false), copt)
		if berr != nil {
			return nil, nil, fmt.Errorf("snapshot: capture workspace %s: %w", w.ID, berr)
		}
		treeID := tr.ID()
		treeIDs = append(treeIDs, treeID)
		metas = append(metas, remotesync.MetaWorkspace{
			ID: w.ID, Name: w.Name, ParentKind: w.ParentKind, ParentID: w.ParentID,
			Tree: treeID.String(), BaseVersion: w.BaseVersion.String(), BaseLine: w.BaseLine,
			TaskDesc: w.TaskDesc, State: meta.StateActive, Materialize: w.Materialize,
			Hidden: w.Hidden, Kind: w.Kind, LandedTS: w.LandedTS,
			CreatedTS: w.CreatedTS, UpdatedTS: w.UpdatedTS,
		})
	}
	return metas, treeIDs, nil
}

func treeStrings(ids []hash.ID) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, id.String())
	}
	return out
}

// MarshalResult 是 CLI 输出 JSON 的便捷封装（不改变结果结构）。
func MarshalResult(v any) ([]byte, error) { return json.Marshal(v) }
