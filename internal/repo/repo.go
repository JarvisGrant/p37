// Package repo 实现仓库级操作：init / import / land / revert / 状态（§2、§7）。
package repo

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/chenyiwen/p37/internal/capture"
	"github.com/chenyiwen/p37/internal/cas"
	"github.com/chenyiwen/p37/internal/events"
	"github.com/chenyiwen/p37/internal/hash"
	"github.com/chenyiwen/p37/internal/meta"
	"github.com/chenyiwen/p37/internal/mountmgr"
	"github.com/chenyiwen/p37/internal/op"
	"github.com/chenyiwen/p37/internal/tree"
	"github.com/chenyiwen/p37/internal/version"
	"github.com/chenyiwen/p37/internal/workspace"
)

// DefaultEpochSize 是 epoch 的版本数默认值（§9.4，附录 B 的 retention.epoch_size）。
const DefaultEpochSize = 50

// AgentImporter 是 import 产生的版本的 agent 名。
const AgentImporter = "p37-import"

// Repo 是一个已打开的仓库。
type Repo struct {
	Root  string
	DB    *meta.DB
	Store *cas.Store
	MM    *mountmgr.Manager
	WS    *workspace.Manager
	// Ignore 是生效的忽略规则。
	Ignore *tree.Ignore
	// CaptureOpt 是采集参数。
	CaptureOpt capture.Options

	// epochSize 是 epoch 的版本数（§9.4）。
	epochSize int
	// gc 是保留与回收参数（§10）。
	gc GCOptions
	// redactTaskDesc 为真时血缘（journal）不落任务描述原文
	// （附录 B 的 journal.redact_task_desc）。
	redactTaskDesc bool
	// exportRoot 非空时，repo_export 的 dest_dir 必须位于该目录之下。
	// 这是防止 MCP 调用方把文件写到任意路径的服务端护栏。
	exportRoot string

	// eventsSocket 是语义事件的本地 unix socket；为空表示不上报。
	eventsSocket string

	// syncMu 避免同一 repo 同时跑 push/fetch/pull。
	syncMu sync.Mutex
	// landSem 限制并发进入 land 流水线的请求数（超出即拒绝）。
	landSem chan struct{}
	// landMu 串行化整条 land 流水线（§7.4：一条全局 land 队列）。
	landMu sync.Mutex
	// objMu 保护「对象写入」与 GC 的互斥：外部 ws_sync/ws_diff 持读锁，
	// GC 在 landMu 之后持写锁。这样并发 sync 写出的对象不会在落 op 之前
	// 被 GC 当成不可达删掉。land 内部采集已由 landMu 与 GC 互斥，不取此锁。
	objMu sync.RWMutex
	// maxMatches 是 place 的匹配上限（merge.max_matches）。
	maxMatches int
}

func (r *Repo) maxMatchesOrDefault() int {
	if r.maxMatches > 0 {
		return r.maxMatches
	}
	return op.DefaultMaxMatches
}

// Errors
var (
	// ErrAlreadyInitialized 表示仓库已存在。
	ErrAlreadyInitialized = errors.New("repo: 仓库已初始化")
	// ErrNotInitialized 表示仓库不存在或未初始化。
	ErrNotInitialized = errors.New("repo: 仓库未初始化")
	// ErrLandConflict 表示 land 时存在未决冲突。
	ErrLandConflict = errors.New("repo: land 存在未决冲突")
	// ErrNotDirty 表示没有改动可落地。
	ErrNotDirty = errors.New("repo: 无改动")
	// ErrLandQueueFull 表示 land 队列已满。
	ErrLandQueueFull = errors.New("repo: land 队列已满")
	// ErrDestNotEmpty 表示 repo_export 的目标目录非空。
	ErrDestNotEmpty = errors.New("repo: 导出目标目录非空")
	// ErrInvalidDest 表示 repo_export 的目标目录非法（相对路径、仓库内、
	// 符号链接或越过 export_root）。
	ErrInvalidDest = errors.New("repo: 非法导出目录")
	// ErrIdemConflict 表示同一个幂等键被用于不同的 land 请求。
	ErrIdemConflict = errors.New("repo: 幂等键被用于不同请求")
)

// IdemConflictError 带出首次请求与本次请求的差异。
type IdemConflictError struct {
	Key       string
	Field     string
	Existing  string
	Requested string
}

func (e *IdemConflictError) Error() string {
	return "repo: 幂等键被用于不同请求: key=" + e.Key + " " + e.Field +
		" existing=" + e.Existing + " requested=" + e.Requested
}

func (e *IdemConflictError) Unwrap() error { return ErrIdemConflict }

// Options 配置打开仓库。
type Options struct {
	Ignore         *tree.Ignore
	ExtraIgnore    []string
	Capture        capture.Options
	Materialize    mountmgr.Mode
	InodeReliable  bool
	BaseCacheBytes int64
	// LandQueueMax 是 land 队列容量；超出即拒绝（LAND_QUEUE_FULL，§11.5）。
	// 0 表示使用 DefaultLandQueueMax。
	LandQueueMax int
	// RemountWorkspaces 为真时在 Open 阶段恢复全部活跃工作区的挂载
	// （§7.7 步骤 3）。**只有常驻 daemon 应该打开它**：CLI 每次调用都重挂
	// 既慢又会与 daemon 打架。
	RemountWorkspaces bool

	// EpochSize 是 epoch 的版本数（§9.4）。0 表示 DefaultEpochSize。
	EpochSize int
	// ExportRoot 限制 repo_export 的目标目录范围（绝对路径）。
	// 为空表示只要求目标在仓库目录之外；非空时还必须位于该目录之下。
	ExportRoot string
	// EventsSocket 是语义事件上报的本地 unix socket；为空表示关闭。
	EventsSocket string
	// MaxActive / MaxDepth / MaxFanout 覆盖工作区上限（附录 B）。
	// 0 表示硬上限；只能调小，不能调大（D20）。
	MaxActive int
	MaxDepth  int
	MaxFanout int
	// MaxHidden 是隐藏 merge/preview 工作区上限（不占 max_active）。
	// 0 表示 workspace 包默认值 32。
	MaxHidden int
	// MaxMatches 是 place 的匹配上限（附录 B 的 merge.max_matches）。
	// 0 表示 op.DefaultMaxMatches。
	MaxMatches int
	// GC 是保留与回收参数（§10）。
	GC GCOptions
	// RedactTaskDesc 为真时血缘不写任务描述原文
	// （附录 B 的 journal.redact_task_desc）。
	RedactTaskDesc bool
	// TombstoneTTL 是工作区回收记录保留窗口；<=0 取 7 天。
	TombstoneTTL time.Duration
}

// GCOptions 是保留与回收的参数（§10.3、§10.4）。
type GCOptions struct {
	// KeepVersions 是始终保留的最近版本数。
	KeepVersions int
	// KeepEpochs 是保留 checkpoint 的 epoch 数。
	KeepEpochs int
	// ScrubSample 是 scrub 的抽样比例（0–1）。
	ScrubSample float64
	// VerifyOnRead 是读时校验策略："off" / "sample" / "always"。
	VerifyOnRead string
}

// DefaultGCOptions 返回附录 B 的默认值。
func DefaultGCOptions() GCOptions {
	return GCOptions{KeepVersions: 50, KeepEpochs: 20, ScrubSample: 0.01, VerifyOnRead: "sample"}
}

// DefaultLandQueueMax 是 land 队列的默认容量（附录 B 的 daemon.land_queue_max）。
const DefaultLandQueueMax = 256

// Open 打开一个已初始化的仓库，并做启动自检与 land 修复（§7.7）。
func Open(root string, opt Options) (*Repo, error) {
	p37 := filepath.Join(root, ".p37")
	if _, err := os.Stat(p37); err != nil {
		return nil, fmt.Errorf("%w: %s", ErrNotInitialized, root)
	}

	db, err := meta.Open(root)
	if err != nil {
		return nil, err
	}
	// v1 -> v2 自动迁移（升级前备份）。显式 p37 migrate 也会走同一路径。
	if _, err := db.MigrateIfNeeded(); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := db.CheckFormat(); err != nil {
		_ = db.Close()
		return nil, err
	}
	// 兼容老仓库：补齐后续版本新增的列（幂等）。放在 CheckFormat 之后，
	// 避免对未初始化/未来版本的库做任何写入。
	if err := db.EnsureSchema(); err != nil {
		_ = db.Close()
		return nil, err
	}
	db.SetTombstoneTTL(opt.TombstoneTTL)
	// 目录迁移/应用卷重挂后，repo.root 可能还是旧路径。以实际打开路径为准
	// 自愈，避免 repo_info/persistence 继续展示 旧路径。
	if rp, err := db.GetRepo(); err == nil && rp.Root != "" && rp.Root != root {
		_ = db.UpdateRepoRoot(root)
	}

	bs, err := cas.NewLocalFS(p37)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	store := cas.NewStore(cas.NewPackStore(bs), db.ObjectIndex())
	// format_ver=3 迁移会重建 object_index 缓存；首次打开时按磁盘对象回填。
	if n, cerr := db.ObjectIndex().Count(); cerr == nil && n == 0 {
		if _, rerr := store.RebuildIndex(); rerr != nil {
			_ = db.Close()
			return nil, fmt.Errorf("repo: 重建 object_index 失败: %w", rerr)
		}
	}

	mm, err := mountmgr.New(root, mountmgr.Options{
		BaseCacheBytes: opt.BaseCacheBytes,
		InodeReliable:  opt.InodeReliable,
	})
	if err != nil {
		_ = db.Close()
		return nil, err
	}

	// 常驻 daemon 打开仓库时，清掉上次会话遗留的 overlay 基底缓存。
	// 基底是纯派生数据；活跃工作区的 base_tree 从 DB 读出保护，绝不会删
	// 正在被 lowerdir 引用的目录。CLI 进程不执行，避免和运行中的 daemon 打架。
	if opt.RemountWorkspaces {
		if wsList, werr := db.ListWorkspaces(); werr == nil {
			keep := make(map[hash.ID]bool, len(wsList))
			for _, w := range wsList {
				// 保护未落地的 workspace；已落地但仍有 overlay 挂载的也保护。
				// 已落地且已卸载的行不应再钉住基底缓存（否则缓存永远清不掉）。
				if w.LandedTS == 0 || mm.IsMounted(w.ID) {
					keep[w.BaseTree] = true
				}
			}
			if removed, bytes, perr := mm.PruneBases(keep); perr != nil {
				log.Printf("repo: prune overlay bases: %v", perr)
			} else if removed > 0 {
				log.Printf("repo: pruned %d overlay bases (%d bytes)", removed, bytes)
			}
		}
	}

	ig := opt.Ignore
	if ig == nil {
		extra := opt.ExtraIgnore
		// §3.4：仓库根的 .p37ignore 与配置 ignore_extra 合并（文件在后，
		// 后匹配的规则覆盖先匹配的）。文件缺失或无规则都不报错。
		if lines, err := tree.LoadIgnoreFile(root); err != nil {
			_ = db.Close()
			return nil, err
		} else if len(lines) > 0 {
			extra = append(append([]string{}, extra...), lines...)
		}
		ig, err = tree.NewIgnore(true, extra)
		if err != nil {
			_ = db.Close()
			return nil, err
		}
	}

	copt := opt.Capture
	if copt.ProbeBytes == 0 {
		copt = capture.DefaultOptions()
	}
	// 粗粒度 mtime 文件系统（部分 CI 的 /tmp、容器 overlay）上，快路径会把
	// 同一时间刻度内的修改误判为未变。VM 平台的 ext4 不需要；CI/调试可显式关闭。
	if os.Getenv("P37_FORCE_HASH") == "1" {
		copt.ForceHash = true
	}

	var r *Repo
	ws := workspace.New(root, db, store, mm, workspace.Options{
		Ignore:             ig,
		Capture:            copt,
		MaterializeDefault: opt.Materialize,
		InodeReliable:      opt.InodeReliable,
		MaxActive:          opt.MaxActive,
		MaxDepth:           opt.MaxDepth,
		MaxFanout:          opt.MaxFanout,
		MaxHidden:          opt.MaxHidden,
		MaxMatches:         opt.MaxMatches,
		OnSync: func(wsID string) {
			if r != nil {
				r.EmitWorkspaceChanged(wsID)
			}
		},
	})

	// 启动修复：refs/mainline 是 land 的提交点。若进程在
	// writeHead(refs) 与 SetMainlineHead(DB) 之间崩溃，必须先按 refs
	// 向前完成提交，再让 ReconcileLand 收尾；反过来会被误判为未提交而回滚。
	if err := reconcileMainlineRef(db, store); err != nil {
		_ = db.Close()
		return nil, err
	}
	// 启动修复：补做/回滚未完成的 land（§7.7 步骤 2）。
	if _, err := db.ReconcileLand(); err != nil {
		_ = db.Close()
		return nil, err
	}

	qmax := opt.LandQueueMax
	if qmax <= 0 {
		qmax = DefaultLandQueueMax
	}
	epoch := opt.EpochSize
	if epoch <= 0 {
		epoch = DefaultEpochSize
	}
	gc := opt.GC
	if gc.KeepVersions <= 0 {
		gc.KeepVersions = DefaultGCOptions().KeepVersions
	}
	if gc.KeepEpochs <= 0 {
		gc.KeepEpochs = DefaultGCOptions().KeepEpochs
	}
	if gc.VerifyOnRead == "" {
		gc.VerifyOnRead = DefaultGCOptions().VerifyOnRead
	}
	// 读时校验策略（§8.3、附录 B 的 gc.verify_on_read）。
	store.SetVerifyOnRead(cas.ParseVerifyMode(gc.VerifyOnRead))

	r = &Repo{Root: root, DB: db, Store: store, MM: mm, WS: ws,
		Ignore: ig, CaptureOpt: copt, epochSize: epoch, gc: gc,
		redactTaskDesc: opt.RedactTaskDesc,
		exportRoot:     opt.ExportRoot,
		eventsSocket:   opt.EventsSocket,
		maxMatches:     opt.MaxMatches,
		landSem:        make(chan struct{}, qmax)}
	// 步骤 3：恢复活跃工作区的挂载。**必须在 land 修复之后**，因为修复可能
	// 焚毁/恢复工作区。只重建挂载，upper 层原样保留。
	if opt.RemountWorkspaces {
		if _, err := ws.RemountAll(); err != nil {
			_ = r.Close()
			return nil, err
		}
	}
	if err := r.reconcileLandInto(); err != nil {
		_ = r.Close()
		return nil, err
	}
	// daemon 启动的兜底回收：
	//   - workspaces/ 下没有行引用的孤儿目录（崩溃残留 / Drop 清理失败）；
	//   - 超过 preview 过期时间的隐藏 merge/preview 工作区（老版本会持续累积）。
	// 只在 daemon 模式执行：CLI 每次调用都扫盘既慢又容易与运行中的 daemon 抢活。
	if opt.RemountWorkspaces {
		if reaped, err := ws.ReapOrphanDirs(); err != nil {
			log.Printf("p37: 孤儿工作区目录清理有失败项: %v", err)
			if len(reaped) > 0 {
				log.Printf("p37: 已清理孤儿目录 %d 个: %v", len(reaped), reaped)
			}
		} else if len(reaped) > 0 {
			log.Printf("p37: 已清理孤儿目录 %d 个: %v", len(reaped), reaped)
		}
		if reaped, err := ws.ReapStaleHidden(24 * time.Hour); err != nil {
			log.Printf("p37: 过期隐藏工作区清理有失败项: %v", err)
		} else if len(reaped) > 0 {
			log.Printf("p37: 已清理过期隐藏工作区 %d 个: %v", len(reaped), reaped)
		}
		if n, err := ws.SweepClaims(); err != nil {
			log.Printf("p37: 工作区 claim 清理有失败项: %v", err)
		} else if n > 0 {
			log.Printf("p37: 已清理工作区 claim %d 条", n)
		}
		_, _ = db.DeleteExpiredKV(time.Now().UnixMilli())
	}
	return r, nil
}

// journalTask 按 journal.redact_task_desc 决定写入血缘的任务描述。
//
// 为真时只保留「有这个版本」的事实，不持久化任务描述原文（隐私）。
func (r *Repo) journalTask(desc string) string {
	if r.redactTaskDesc {
		return ""
	}
	return desc
}

// Pack 把松散的小对象合并进 pack 文件（§9 P2 的离线打包）。
// 与 land 互斥（共用 landMu）：打包会删除松散对象，若与 land 并发，land
// 可能正好在它删完之后去读那个对象。
func (r *Repo) Pack(opt cas.PackOptions) (cas.PackResult, error) {
	r.landMu.Lock()
	defer r.landMu.Unlock()
	res, err := r.Store.PackLoose(opt)
	if err != nil {
		return res, err
	}
	if err := r.Store.Flush(); err != nil {
		return res, err
	}
	return res, nil
}

// WithExclusive 在持有 land 互斥锁的情况下执行 fn。
//
// 供同步打包使用：生成增量包期间必须保证 head 与历史不被并发修改，否则
// 包的 base/result 和对象闭包会对不上。
func (r *Repo) WithExclusive(fn func() error) error {
	r.landMu.Lock()
	defer r.landMu.Unlock()
	return fn()
}

// AdvanceHead 把主干快进到 target（同步拉取用）。
//
// 只做快进：调用方必须先确认当前 head 是 target 的祖先。版本对象必须已存在于
// 本地（拉取时已导入）。
func (r *Repo) AdvanceHead(target hash.ID, epoch uint64) error {
	r.landMu.Lock()
	defer r.landMu.Unlock()

	if _, err := r.DB.GetVersion(target); err != nil {
		return fmt.Errorf("repo: 目标版本不存在: %w", err)
	}
	old, hadOld, err := r.DB.Head()
	if err != nil {
		return err
	}
	// 这是快进，不是 reset：调用方用 fetch 时算出的 ahead/diverged 可能在
	// 下载期间已经过期，绝不能凭旧快照把本地刚 land 的 head 覆盖回去。
	if hadOld && old != target {
		anc, aerr := r.DB.IsAncestor(old, target)
		if aerr != nil {
			return aerr
		}
		if !anc {
			// 空仓库的初始 v0 与远端首版本必然不同 id（时间戳不同），但它
			// 没有任何用户内容；允许像 git 在空仓库上 pull 一样直接替换。
			emptyInit := false
			if ov, verr := r.DB.GetVersion(old); verr == nil && ov.Parent.IsZero() &&
				ov.Agent == "p37-init" {
				if wss, werr := r.DB.ListWorkspaces(); werr == nil && len(wss) == 0 {
					emptyInit = true
				}
			}
			if !emptyInit {
				return fmt.Errorf("%w: current=%s target=%s", ErrTargetNotAncestor, old, target)
			}
		}
	}
	chain, err := r.DB.VersionChain(target)
	if err != nil {
		return err
	}
	if err := r.writeHead(target); err != nil {
		return err
	}
	if err := r.DB.SetMainlineHead(target, int64(len(chain)), epoch); err != nil {
		return err
	}
	// 拉取到空仓库时，本地只有一个 p37-init 的空版本；让它留在 log 里会造成
	// 「多出一版」的困惑。仅在没有任何工作区引用它时删除。
	if hadOld && old != target {
		if ov, err := r.DB.GetVersion(old); err == nil &&
			ov.Parent.IsZero() && ov.Agent == "p37-init" {
			if wss, err := r.DB.ListWorkspaces(); err == nil && len(wss) == 0 {
				_ = r.DB.DeleteVersion(old)
			}
		}
	}
	return nil
}

// EpochSize 返回生效的 epoch 版本数（§9.4）。
func (r *Repo) EpochSize() int { return r.epochSize }

// GCOptions 返回生效的保留与回收参数（§10）。
func (r *Repo) GCOptions() GCOptions { return r.gc }

// enterLand 取得一个 land 名额；队列满时立即失败（不阻塞）。
func (r *Repo) enterLand() (release func(), err error) {
	select {
	case r.landSem <- struct{}{}:
		return func() { <-r.landSem }, nil
	default:
		return nil, fmt.Errorf("%w（上限 %d）", ErrLandQueueFull, cap(r.landSem))
	}
}

// Init 创建一个空仓库，并写入 v0（空树）。
func Init(root string, opt Options) (*Repo, error) {
	p37 := filepath.Join(root, ".p37")
	if _, err := os.Stat(filepath.Join(p37, "p37.db")); err == nil {
		return nil, fmt.Errorf("%w: %s", ErrAlreadyInitialized, root)
	}
	for _, d := range []string{p37, filepath.Join(p37, "tmp")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, err
		}
	}

	db, err := meta.Open(root)
	if err != nil {
		return nil, err
	}
	if err := db.Init(root); err != nil {
		_ = db.Close()
		return nil, err
	}
	_ = db.Close()

	r, err := Open(root, opt)
	if err != nil {
		return nil, err
	}

	// 覆盖初始 v0（空树）。
	empty := &tree.Tree{}
	tid, err := r.Store.PutTree(empty)
	if err != nil {
		return nil, err
	}
	v := version.New(hash.Zero, tid, 0, "p37-init", "init", time.Now().UnixMilli(), "init")
	def, _ := r.DB.DefaultLine()
	if def == "" {
		def = "main"
	}
	if err := r.DB.Bootstrap(root, v, def, nil); err != nil {
		return nil, err
	}
	if err := r.writeHead(v.ID()); err != nil {
		return nil, err
	}
	return r, nil
}

// ImportOptions 控制 repo_import 的替换策略。
type ImportOptions struct {
	// Force 允许覆盖一个已有内容的初始 v0（仍然只允许 version_count<=1）。
	Force bool
}

// Import 把 srcdir 的目录树作为 v0 导入（§2.1）。
//
// 覆盖已有的 v0（空树），因此只能在尚无后续版本时调用。
func (r *Repo) Import(srcDir string) (hash.ID, error) {
	return r.ImportWithOptions(srcDir, ImportOptions{})
}

// ImportWithOptions 是 Import 的显式版本。
//
// 正确顺序：先构建完整对象树并 flush，再进一个 SQLite 事务退休旧 v0、
// 插入新 v0、更新 head/line，最后写 refs。任何一步失败都不会出现
// “head 指向已删除版本”的半成品。
func (r *Repo) ImportWithOptions(srcDir string, opt ImportOptions) (hash.ID, error) {
	res, err := r.ImportV0(srcDir, opt.Force)
	if err != nil {
		return hash.ID{}, err
	}
	def, _ := r.DB.DefaultLine()
	name := ""
	if m, merr := ReadMeta(r.Root); merr == nil && m != nil {
		name = m.Name
	}
	_ = UpdateInitState(filepath.Join(r.Root, ".p37"), r.Root, name, def,
		res.VersionID.String(), res.Imported)
	r.emit(events.RepoImported, res.VersionID.String(), "")
	return res.VersionID, nil
}

// writeHead 原子写入 refs/mainline（§7.3）。
//
// 这是 land 的唯一提交点，因此**先**把此前写入的全部对象落盘，再推进 head：
// 保证「head 指向的对象一定已持久」这一不变量。
func (r *Repo) writeHead(id hash.ID) error {
	if err := r.Store.Flush(); err != nil {
		return fmt.Errorf("repo: 对象落盘失败: %w", err)
	}
	key := "refs/mainline"
	cur, err := r.Store.BlobStore().Stat(key)
	etag := ""
	if err == nil {
		etag = cur.ETag
	} else if !errors.Is(err, cas.ErrNotExist) {
		return err
	}
	_, err = r.Store.BlobStore().PutIfMatch(key, etag, []byte(id.String()+"\n"))
	return err
}

// reconcileMainlineRef 以 refs/mainline 为提交点，修复 DB head 落后。
//
// 场景：CommitLand 已提交 version/landed_ws，writeHead 已推进 refs，但
// SetMainlineHead 之前进程崩溃。此时 refs 是唯一权威，必须向前完成提交。
func reconcileMainlineRef(db *meta.DB, store *cas.Store) error {
	rc, _, err := store.BlobStore().Get("refs/mainline")
	if err != nil {
		if errors.Is(err, cas.ErrNotExist) {
			return nil
		}
		return err
	}
	b, err := io.ReadAll(io.LimitReader(rc, 256))
	_ = rc.Close()
	if err != nil {
		return err
	}
	id, err := hash.Parse(strings.TrimSpace(string(b)))
	if err != nil {
		return nil // 损坏的 refs 交给 fsck/repair，不在打开路径猜测
	}
	if _, err := db.GetVersion(id); err != nil {
		return nil // refs 指向不存在的版本：保留 DB head，交给 integrity 报告
	}
	head, ok, err := db.Head()
	if err != nil {
		return err
	}
	if ok && head == id {
		return nil
	}
	if ok {
		refsAhead, aerr := db.IsAncestor(head, id) // DB head -> refs
		if aerr != nil {
			return aerr
		}
		dbAhead, derr := db.IsAncestor(id, head) // refs -> DB head
		if derr != nil {
			return derr
		}
		switch {
		case refsAhead:
			// 旧协议（v1 CommitLand）先写 refs 再推 DB head；按 refs 补齐。
		case dbAhead:
			// v2 CommitLineLand 在同一个 SQLite 事务里推进了 line/mainline
			// head，refs 只是提交后的镜像。这里若按 refs 倒退，会把已经
			// 成功提交的 land 回滚掉。把 refs 追平到 DB head 即可。
			if err := writeMainlineRefStore(store, head); err != nil {
				return err
			}
			log.Printf("repo: %s refs/mainline 落后于 DB head，已追平到 %s", db.Path(), head.String()[:16])
			return nil
		default:
			// 两边分叉：交给 integrity/fsck 报告，不做猜测。
			return nil
		}
	}
	rp, err := db.GetRepo()
	if err != nil {
		return err
	}
	count, err := db.CountVersions()
	if err != nil {
		return err
	}
	if err := db.SetMainlineHead(id, count, rp.Epoch); err != nil {
		return err
	}
	ids, err := db.LandedWSIDs(id.String())
	if err != nil {
		return err
	}
	if len(ids) > 0 {
		if err := db.FinishLand(ids); err != nil {
			return err
		}
	}
	log.Printf("repo: %s 按 refs/mainline 补齐未完成的 land %s", db.Path(), id.String()[:16])
	return nil
}

// writeMainlineRefStore 用已打开的 store 写 refs/mainline。
func writeMainlineRefStore(store *cas.Store, head hash.ID) error {
	if head.IsZero() {
		return errors.New("repo: 空 head 不能写 refs/mainline")
	}
	key := "refs/mainline"
	cur, err := store.BlobStore().Stat(key)
	etag := ""
	if err == nil {
		etag = cur.ETag
	} else if !errors.Is(err, cas.ErrNotExist) {
		return err
	}
	_, err = store.BlobStore().PutIfMatch(key, etag, []byte(head.String()+"\n"))
	return err
}

// Sync 采集一个工作区（workspace.Manager.Sync 的便捷入口）。
// Sync 采集工作区。外部调用必须走这里而不是 WS.Sync：GC 会用 objMu 的写锁
// 与采集互斥，避免删掉采集刚写入、尚未被 op 引用的对象。
func (r *Repo) Sync(wsID string) error {
	r.objMu.RLock()
	defer r.objMu.RUnlock()
	return r.WS.Sync(wsID)
}

// LiveWorkspaces 返回当前应当被 fs watcher 监听的工作区（id → 目录）。
//
// 只包含 active / conflicted 且**确实可读**的工作区：broken（目录缺失或未挂载）
// 与中间态（rebasing / integrating）都不监听 —— 前者监听的是空目录，后者
// 的采集会被 Sync 自己拒绝。
func (r *Repo) LiveWorkspaces() (map[string]string, error) {
	all, err := r.DB.ListWorkspaces()
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(all))
	for i := range all {
		w := &all[i]
		switch w.State {
		case meta.StateActive, meta.StateConflicted:
		default:
			continue
		}
		dir := r.MM.WorkspaceDir(w.ID)
		if !r.MM.IsMounted(w.ID) && w.Materialize == meta.MaterializeOverlay {
			continue // 未挂载 -> 目录是空的，监听没有意义
		}
		out[w.ID] = dir
	}
	return out, nil
}

// Ignored 报告工作区内的仓库相对路径是否被 ignore 规则排除。
// watcher 与 capture 共用同一份规则，避免监听集合和采集集合分叉。
func (r *Repo) Ignored(wsID, rel string, isDir bool) bool {
	_ = wsID
	if r == nil || r.Ignore == nil {
		return false
	}
	rel = filepath.ToSlash(strings.TrimPrefix(rel, "/"))
	if rel == "" || rel == "." {
		return false
	}
	return r.Ignore.Match(rel, isDir)
}

// Head 返回主干 head。
func (r *Repo) Head() (hash.ID, bool, error) { return r.DB.Head() }

// Close 关闭仓库。
func (r *Repo) Close() error { return r.DB.Close() }

// VersionSummary 是 version_log 的一项。
type VersionSummary struct {
	ID        hash.ID
	Parent    hash.ID
	TS        int64
	Agent     string
	Task      string
	Epoch     uint64
	Files     int
	Additions int
	Deletions int
}

// Log 返回版本列表。
func (r *Repo) Log(limit int, beforeTS int64) ([]VersionSummary, error) {
	rows, err := r.DB.ListVersions(limit, beforeTS)
	if err != nil {
		return nil, err
	}
	out := make([]VersionSummary, 0, len(rows))
	for _, row := range rows {
		out = append(out, VersionSummary{
			ID: row.ID, Parent: row.Parent, TS: row.TS,
			Agent: row.Agent, Task: row.Task, Epoch: row.Epoch,
		})
	}
	return out, nil
}

// Status 是 repo_status 的仓库部分。
type Status struct {
	Root         string
	MainlineHead hash.ID
	HasHead      bool
	VersionCount int64
	Epoch        uint64
	LastLandTS   int64
	FormatVer    int
	Workspaces   int
}

// Status 返回仓库状态。
func (r *Repo) Status() (*Status, error) {
	rp, err := r.DB.GetRepo()
	if err != nil {
		return nil, err
	}
	nWS, err := r.DB.CountWorkspaces()
	if err != nil {
		return nil, err
	}
	var lastTS int64
	if !rp.MainlineHead.IsZero() {
		if v, err := r.DB.GetVersion(rp.MainlineHead); err == nil {
			lastTS = v.TS
		}
	}
	return &Status{
		Root:         rp.Root,
		MainlineHead: rp.MainlineHead,
		HasHead:      !rp.MainlineHead.IsZero(),
		VersionCount: rp.VersionCount,
		Epoch:        rp.Epoch,
		LastLandTS:   lastTS,
		FormatVer:    rp.FormatVer,
		Workspaces:   nWS,
	}, nil
}

// journalOps 构造 journal 的 ops_json（§12.1）。
func journalOps(ops []op.Op) string {
	type item struct {
		OpID    string `json:"op_id"`
		Path    string `json:"path"`
		Kind    string `json:"kind"`
		Added   int    `json:"added"`
		Removed int    `json:"removed"`
	}
	items := make([]item, 0, len(ops))
	for i := range ops {
		o := &ops[i]
		add, del := 0, 0
		for _, h := range o.Hunks {
			add += len(h.Insert)
			del += len(h.Remove)
		}
		items = append(items, item{OpID: o.ID, Path: o.Path, Kind: string(o.Kind),
			Added: add, Removed: del})
	}
	b, err := json.Marshal(items)
	if err != nil {
		return "[]"
	}
	return string(b)
}

// toJSONLines / toJSONStrings 把行序列编码为 JSON 字符串数组（用于冲突展示）。
func toJSONLines(ls [][]byte) string {
	ss := make([]string, len(ls))
	for i, l := range ls {
		ss[i] = string(l)
	}
	return toJSONStrings(ss)
}

func toJSONStrings(ss []string) string {
	b, err := json.Marshal(ss)
	if err != nil {
		return "[]"
	}
	return string(b)
}

// captureDiff 是 capture.Diff 的薄包装，避免 repo 直接依赖 capture 的类型别名。
func captureDiff(src capture.ObjectWriter, wsID string, base, next *tree.Tree, opt capture.Options) ([]op.Op, error) {
	return capture.Diff(wsID, base, next, src, opt)
}

// BeginSync 尝试取得该 repo 的同步独占权。返回 false 表示已有同步在跑。
func (r *Repo) BeginSync() (func(), bool) {
	if !r.syncMu.TryLock() {
		return nil, false
	}
	return r.syncMu.Unlock, true
}
