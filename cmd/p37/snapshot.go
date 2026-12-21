package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/chenyiwen/p37/snapshot"
)

// cmdSnapshot 实现 `p37 snapshot <root> push|restore ...`。
//
// 这是给宿主/平台调用的通用内容寻址快照命令：远端地址与临时凭证由参数/环境
// 变量传入，不依赖仓库内 config.toml，也不会把凭证写入仓库。
func cmdSnapshot(root string, args []string, out, errw io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(errw, "用法: p37 snapshot <root> push|restore [--endpoint ... --region ... --bucket ... --prefix ...] [--backend dir --dir ...] [--full] [--no-prune]")
		return 2
	}
	sub := args[0]
	cfg := snapshot.Config{}
	for i := 1; i < len(args); i++ {
		a := args[i]
		next := func() (string, bool) {
			if i+1 >= len(args) {
				fmt.Fprintf(errw, "%s 需要参数\n", a)
				return "", false
			}
			i++
			return args[i], true
		}
		var v string
		var ok bool
		switch {
		case a == "--endpoint":
			if v, ok = next(); !ok {
				return 2
			}
			cfg.Endpoint = v
		case strings.HasPrefix(a, "--endpoint="):
			cfg.Endpoint = strings.TrimPrefix(a, "--endpoint=")
		case a == "--region":
			if v, ok = next(); !ok {
				return 2
			}
			cfg.Region = v
		case strings.HasPrefix(a, "--region="):
			cfg.Region = strings.TrimPrefix(a, "--region=")
		case a == "--bucket":
			if v, ok = next(); !ok {
				return 2
			}
			cfg.Bucket = v
		case strings.HasPrefix(a, "--bucket="):
			cfg.Bucket = strings.TrimPrefix(a, "--bucket=")
		case a == "--prefix":
			if v, ok = next(); !ok {
				return 2
			}
			cfg.Prefix = v
		case strings.HasPrefix(a, "--prefix="):
			cfg.Prefix = strings.TrimPrefix(a, "--prefix=")
		case a == "--backend":
			if v, ok = next(); !ok {
				return 2
			}
			cfg.Backend = v
		case strings.HasPrefix(a, "--backend="):
			cfg.Backend = strings.TrimPrefix(a, "--backend=")
		case a == "--dir":
			if v, ok = next(); !ok {
				return 2
			}
			cfg.Dir = v
		case strings.HasPrefix(a, "--dir="):
			cfg.Dir = strings.TrimPrefix(a, "--dir=")
		case a == "--path-style":
			cfg.PathStyle = true
		case a == "--full":
			cfg.Full = true
		case a == "--no-prune":
			cfg.Prune = false
		case a == "--json":
			// 始终输出 JSON，保留参数兼容。
		default:
			fmt.Fprintf(errw, "未知参数 %q\n", a)
			return 2
		}
	}
	if !cfg.Prune && sub == "push" {
		cfg.Prune = false
	}
	if sub == "push" && !hasArgFlag(args, "--no-prune") {
		cfg.Prune = true
	}
	var (
		res any
		err error
	)
	ctx := context.Background()
	switch sub {
	case "push":
		res, err = snapshot.Push(ctx, root, cfg)
	case "restore":
		res, err = snapshot.Restore(ctx, root, cfg)
	default:
		fmt.Fprintf(errw, "未知 snapshot 子命令 %q\n", sub)
		return 2
	}
	if err != nil {
		return fail(errw, err)
	}
	b, _ := json.Marshal(res)
	fmt.Fprintln(out, string(b))
	return 0
}

func hasArgFlag(args []string, flag string) bool {
	for _, a := range args {
		if a == flag {
			return true
		}
	}
	return false
}
