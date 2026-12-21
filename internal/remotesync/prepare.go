package remotesync

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/chenyiwen/p37/internal/cas"
	"github.com/chenyiwen/p37/internal/hash"
	"github.com/chenyiwen/p37/internal/meta"
	"github.com/chenyiwen/p37/internal/repo"
)

// Prepare 生成一个同步包并**只写到本地 outbox**（不上传）。
//
// full 为真时强制生成 checkpoint；force 为真时忽略最小版本/字节阈值。
func Prepare(r *repo.Repo, opt Options, force, full bool) (*Manifest, error) {
	opt = opt.withDefaults(r.Root)
	var out *Manifest
	err := r.WithExclusive(func() error {
		m, err := prepareLocked(r, opt, force, full)
		if err != nil {
			return err
		}
		out = m
		return nil
	})
	return out, err
}

func prepareLocked(r *repo.Repo, opt Options, force, full bool) (*Manifest, error) {
	if m, err := prepareMultiCheckpoint(r, opt, force); err != nil || m != nil {
		return m, err
	}
	head, ok, err := r.Head()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("remotesync: 主干尚未初始化")
	}
	base, err := baseForPrepare(r)
	if err != nil {
		return nil, err
	}
	if base == head {
		return nil, ErrUpToDate
	}

	chain, err := r.DB.VersionChain(head) // head -> 最老
	if err != nil {
		return nil, err
	}
	baseIdx := -1
	if !base.IsZero() {
		for i, id := range chain {
			if id == base {
				baseIdx = i
				break
			}
		}
	}

	kind := "delta"
	switch {
	case full, base.IsZero(), baseIdx < 0:
		if !full && !base.IsZero() && baseIdx < 0 {
			return nil, ErrNotAncestor
		}
		kind = "checkpoint"
	case opt.CheckpointEvery > 0 && baseIdx >= opt.CheckpointEvery:
		kind = "checkpoint"
	}

	var newChain []hash.ID // 从新到旧
	if kind == "checkpoint" {
		newChain = chain
	} else {
		newChain = chain[:baseIdx] // head..(base 不含)
	}
	if len(newChain) == 0 {
		return nil, ErrUpToDate
	}
	// 低频策略只约束增量：首次 checkpoint（空远端）总是生成，否则新仓库
	// 版本数不到阈值就永远无法开始同步。
	if !force && kind == "delta" && len(newChain) < opt.MinVersions {
		return nil, ErrNothingToPackage
	}

	newVersions := reverseIDs(newChain)
	newSet, err := collectVersionObjects(r, newVersions)
	if err != nil {
		return nil, err
	}
	if kind == "delta" {
		baseSet, err := collectVersionObjects(r, chain[baseIdx:]) // base 及更老
		if err != nil {
			return nil, err
		}
		for id := range baseSet {
			delete(newSet, id)
		}
	}
	if len(newSet) == 0 {
		return nil, ErrUpToDate
	}

	keys := make([]cas.ObjectKey, 0, len(newSet))
	for k := range newSet {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if c := keys[i].ID.String(); c != keys[j].ID.String() {
			return c < keys[j].ID.String()
		}
		return keys[i].Type < keys[j].Type
	})

	built, err := buildResultFor(r, keys, opt)
	if err != nil {
		return nil, err
	}
	var payloadBytes int64
	for _, p := range built.parts {
		payloadBytes += p.Bytes
	}
	if !force && kind == "delta" && payloadBytes < opt.MinBytes {
		return nil, ErrNothingToPackage
	}

	st, err := r.Status()
	if err != nil {
		return nil, err
	}
	pm, err := collectMeta(r, newVersions)
	if err != nil {
		return nil, err
	}
	metaBytes, err := pm.Encode()
	if err != nil {
		return nil, err
	}
	m := &Manifest{
		Format:        FormatVersion,
		Kind:          kind,
		BaseVersion:   base.String(),
		ResultVersion: head.String(),
		Epoch:         uint64(st.Epoch),
		CreatedTS:     meta.NowMS(),
		ObjectCount:   len(keys),
		RawBytes:      built.raw,
		PayloadBytes:  payloadBytes,
		PayloadHash:   PayloadHash(built.parts),
		MetaBytes:     int64(len(metaBytes)),
		MetaHash:      hash.Sum(metaBytes).String(),
		Versions:      versionStrings(newVersions),
		Parts:         built.parts,
	}
	m.ID = ComputeID(m)

	dir := filepath.Join(opt.Outbox, m.ID)
	if err := os.RemoveAll(dir); err != nil {
		return nil, err
	}
	if err := m.WriteDir(dir, metaBytes, built.bodies); err != nil {
		return nil, err
	}
	if err := r.DB.InsertPackage(meta.PackageRow{
		ID: m.ID, Kind: m.Kind, BaseVersion: m.BaseVersion,
		ResultVersion: m.ResultVersion, Epoch: m.Epoch, CreatedTS: m.CreatedTS,
		ObjectCount: m.ObjectCount, ByteSize: m.PayloadBytes,
		LocalPath: dir, Uploaded: false,
	}); err != nil {
		return nil, err
	}
	return m, nil
}

// PrepareSnapshot 生成应用卷快照同步包（增量或全量 checkpoint）。
//
// 与 Prepare 的区别：
//   - 支持多 line：base 对象闭包取远端 ref 中各 line head 与上次工作区树；
//   - 可附带工作区快照元数据及其树根对象；
//   - 只有元数据变化、没有新对象时也生成合法的空 payload 包。
func PrepareSnapshot(ctx context.Context, r *repo.Repo, remote Remote, opt Options, force, full bool, workspaces []MetaWorkspace, workspaceTrees []hash.ID, repoFiles map[string]string, repoOwner *MetaOwner) (*Manifest, error) {
	opt = opt.withDefaults(r.Root)
	var out *Manifest
	err := r.WithExclusive(func() error {
		m, err := prepareSnapshotLocked(ctx, r, remote, opt, force, full, workspaces, workspaceTrees, repoFiles, repoOwner)
		if err != nil {
			return err
		}
		out = m
		return nil
	})
	return out, err
}

func prepareSnapshotLocked(ctx context.Context, r *repo.Repo, remote Remote, opt Options, force, full bool, workspaces []MetaWorkspace, workspaceTrees []hash.ID, repoFiles map[string]string, repoOwner *MetaOwner) (*Manifest, error) {
	// 本地所有未删除 line 的 head。
	ls, err := r.Lines()
	if err != nil {
		return nil, err
	}
	var roots []hash.ID
	for i := range ls {
		if ls[i].Head.IsZero() {
			continue
		}
		roots = append(roots, ls[i].Head)
	}
	if len(roots) == 0 {
		if h, ok, herr := r.Head(); herr == nil && ok && !h.IsZero() {
			roots = append(roots, h)
		}
	}
	if len(roots) == 0 {
		return nil, fmt.Errorf("remotesync: 主干尚未初始化")
	}
	currentVersions, err := reachableVersions(r, roots)
	if err != nil {
		return nil, err
	}
	currentSet, err := collectVersionObjects(r, currentVersions)
	if err != nil {
		return nil, err
	}
	if err := collectTreeRoots(r, workspaceTrees, currentSet); err != nil {
		return nil, fmt.Errorf("remotesync: 读取工作区快照树失败: %w", err)
	}
	var closureBytes int64
	for k := range currentSet {
		if _, sz, herr := r.Store.HeadTyped(k.Type, k.ID); herr == nil {
			closureBytes += sz
		}
	}

	var ref Ref
	if remote != nil {
		ref, err = remote.GetRef(ctx)
		if err != nil && !errors.Is(err, ErrNoRef) {
			return nil, err
		}
	}
	fullMode := full
	baseSet := map[cas.ObjectKey]bool{}
	baseVersions := map[hash.ID]bool{}
	if !fullMode {
		var baseRoots []hash.ID
		if len(ref.Lines) > 0 {
			for _, lr := range ref.Lines {
				if lr.DeletedTS != 0 || lr.Head == "" {
					continue
				}
				id, perr := hash.Parse(lr.Head)
				if perr != nil {
					fullMode = true
					break
				}
				if !id.IsZero() {
					baseRoots = append(baseRoots, id)
				}
			}
		} else if ref.Head != "" {
			if id, perr := hash.Parse(ref.Head); perr == nil && !id.IsZero() {
				baseRoots = append(baseRoots, id)
			}
		}
		if len(baseRoots) == 0 && len(ref.WorkspaceTrees) == 0 {
			fullMode = true
		}
		if !fullMode {
			for _, id := range baseRoots {
				if _, verr := r.DB.GetVersion(id); verr != nil {
					fullMode = true // 本地缺少远端基准版本，退回 checkpoint 保证可恢复
					break
				}
			}
		}
		if !fullMode {
			bv, berr := reachableVersions(r, baseRoots)
			if berr != nil {
				return nil, berr
			}
			for _, v := range bv {
				baseVersions[v] = true
			}
			bset, cerr := collectVersionObjects(r, bv)
			if cerr != nil {
				fullMode = true
			} else {
				baseSet = bset
				var wr []hash.ID
				for _, s := range ref.WorkspaceTrees {
					id, perr := hash.Parse(s)
					if perr != nil {
						fullMode = true
						break
					}
					wr = append(wr, id)
				}
				if !fullMode {
					if werr := collectTreeRoots(r, wr, baseSet); werr != nil {
						fullMode = true
					}
				}
			}
		}
	}
	if fullMode {
		baseSet = map[cas.ObjectKey]bool{}
		baseVersions = map[hash.ID]bool{}
	}

	newVersions := make([]hash.ID, 0, len(currentVersions))
	for _, v := range currentVersions {
		if fullMode || !baseVersions[v] {
			newVersions = append(newVersions, v)
		}
	}
	newSet := make(map[cas.ObjectKey]bool, len(currentSet))
	for k := range currentSet {
		if fullMode || !baseSet[k] {
			newSet[k] = true
		}
	}
	keys := make([]cas.ObjectKey, 0, len(newSet))
	for k := range newSet {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if c := keys[i].ID.String(); c != keys[j].ID.String() {
			return c < keys[j].ID.String()
		}
		return keys[i].Type < keys[j].Type
	})
	var built *buildResult
	if len(keys) == 0 {
		built = &buildResult{bodies: map[string][]byte{}}
	} else {
		built, err = buildResultFor(r, keys, opt)
		if err != nil {
			return nil, err
		}
	}
	var payloadBytes int64
	for _, p := range built.parts {
		payloadBytes += p.Bytes
	}
	st, err := r.Status()
	if err != nil {
		return nil, err
	}
	pm, err := collectMeta(r, newVersions)
	if err != nil {
		return nil, err
	}
	pm.WorkspaceSnapshot = true
	pm.Workspaces = workspaces
	if len(repoFiles) > 0 {
		pm.RepoFiles = repoFiles
	}
	pm.RepoOwner = repoOwner
	metaBytes, err := pm.Encode()
	if err != nil {
		return nil, err
	}
	def, _ := r.DB.DefaultLine()
	resultHead, herr := r.DB.LineHead(def)
	if herr != nil || resultHead.IsZero() {
		if h, ok2, herr2 := r.Head(); herr2 == nil && ok2 {
			resultHead = h
		}
	}
	if resultHead.IsZero() {
		return nil, fmt.Errorf("remotesync: 无法确定 result version")
	}
	baseVersion := hash.ID{}.String()
	if ref.Head != "" {
		// 即使是强制 checkpoint 也沿用远端当前 head 作为 base，便于 PushRef 做链校验；
		// checkpoint 的增量语义由 Kind 决定，BaseVersion 只用于并发/链推进检查。
		baseVersion = ref.Head
	}
	kind := "delta"
	if fullMode {
		kind = "checkpoint"
	}
	// 包按 CreatedTS 排序恢复；毫秒级时间戳可能相同，必须保证严格递增，
	// 否则同一毫秒内连续推送的 delta/checkpoint 可能乱序。
	createdTS := meta.NowMS()
	if createdTS <= ref.TS {
		createdTS = ref.TS + 1
	}
	m := &Manifest{
		Format:        FormatVersion,
		Kind:          kind,
		BaseVersion:   baseVersion,
		ResultVersion: resultHead.String(),
		Epoch:         uint64(st.Epoch),
		CreatedTS:     createdTS,
		ObjectCount:   len(keys),
		RawBytes:      built.raw,
		PayloadBytes:  payloadBytes,
		PayloadHash:   PayloadHash(built.parts),
		ClosureBytes:  closureBytes,
		MetaBytes:     int64(len(metaBytes)),
		MetaHash:      hash.Sum(metaBytes).String(),
		Versions:      versionStrings(newVersions),
		Parts:         built.parts,
	}
	m.ID = ComputeID(m)
	dir := filepath.Join(opt.Outbox, m.ID)
	if err := os.RemoveAll(dir); err != nil {
		return nil, err
	}
	if err := m.WriteDir(dir, metaBytes, built.bodies); err != nil {
		return nil, err
	}
	if err := r.DB.InsertPackage(meta.PackageRow{
		ID: m.ID, Kind: m.Kind, BaseVersion: m.BaseVersion,
		ResultVersion: m.ResultVersion, Epoch: m.Epoch, CreatedTS: m.CreatedTS,
		ObjectCount: m.ObjectCount, ByteSize: m.PayloadBytes,
		LocalPath: dir, Uploaded: false,
	}); err != nil {
		return nil, err
	}
	return m, nil
}

// buildResult 保存分片字节，供写盘使用。
type buildResult struct {
	parts  []Part
	bodies map[string][]byte
	raw    int64
}

// buildResultFor 把对象集合切成若干 payload 分片（整体 zstd 压缩）。
func buildResultFor(r *repo.Repo, keys []cas.ObjectKey, opt Options) (*buildResult, error) {
	res := &buildResult{bodies: make(map[string][]byte)}
	var (
		cur      []payloadObject
		curBytes int64
	)
	flush := func() {
		if len(cur) == 0 {
			return
		}
		b := encodePayload(cur, opt.CompressLevel)
		name := fmt.Sprintf("payload.part%03d", len(res.parts))
		res.parts = append(res.parts, Part{
			Name: name, Hash: hash.Sum(b).String(),
			Bytes: int64(len(b)), Objects: len(cur),
		})
		res.bodies[name] = b
		cur, curBytes = nil, 0
	}

	for _, k := range keys {
		stored, err := r.Store.GetStoredTyped(k.Type, k.ID)
		if err != nil {
			return nil, fmt.Errorf("remotesync: 读取对象 %s: %w", k.ID, err)
		}
		typ, raw, err := cas.DecodeStored(stored)
		if err != nil {
			return nil, err
		}
		if hash.Sum(raw) != k.ID {
			return nil, fmt.Errorf("remotesync: 对象 %s 内容不符", k.ID)
		}
		res.raw += int64(len(raw))
		if curBytes > 0 && curBytes+int64(len(raw)) > opt.MaxPackageBytes {
			flush()
		}
		cur = append(cur, payloadObject{id: k.ID, typ: typ, raw: raw})
		curBytes += int64(len(raw))
	}
	flush()

	// 只有一个分片时用更直观的名字。
	if len(res.parts) == 1 {
		old := res.parts[0].Name
		res.parts[0].Name = "payload.pack"
		res.bodies["payload.pack"] = res.bodies[old]
		delete(res.bodies, old)
	}
	return res, nil
}

func baseForPrepare(r *repo.Repo) (hash.ID, error) {
	if p, err := r.DB.LastPackage(); err == nil {
		if p.ResultVersion != "" {
			return hash.Parse(p.ResultVersion)
		}
	} else if !errors.Is(err, meta.ErrNotExist) {
		return hash.ID{}, err
	}
	st, err := r.DB.GetSyncState()
	if err != nil {
		return hash.ID{}, err
	}
	if st.RemoteHead == "" {
		return hash.ID{}, nil
	}
	return hash.Parse(st.RemoteHead)
}

func reverseIDs(in []hash.ID) []hash.ID {
	out := make([]hash.ID, len(in))
	for i := range in {
		out[i] = in[len(in)-1-i]
	}
	return out
}

func versionStrings(ids []hash.ID) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = id.String()
	}
	return out
}
