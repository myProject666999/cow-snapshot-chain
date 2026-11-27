# cow-snapshot-chain

在内存中模拟块设备的卷与写时复制（COW）快照链，元数据通过带校验和、序号与版本号的
只追加日志持久化。仅依赖 Go 标准库，Go 1.27 下离线即可构建与测试。

## 入口

`CreateVolume`、`Write`、`Discard`、`Read`、`Snapshot`、`Clone`、
`DeleteSnapshot`、`DeleteVolume`、`Diff`，以及用于诊断的 `Stats`、
`PhysicalBlocksUsed`、`DebugString`。

错误哨兵：`ErrRange`、`ErrExists`、`ErrNotFound`、`ErrCorrupt`、
`ErrUnsupportedVersion`、`ErrClosed`、`ErrInjectedCrash`。

## 快速开始

```go
fsys := cow.NewMemFS()              // 或 cow.OSFS{Dir: "..."} 落盘
s, _ := cow.Open(fsys)
defer s.Close()

_ = s.CreateVolume("v", 8)
_ = s.Write("v", 0, []byte("hello"))
_ = s.Snapshot("v", "s1")
_ = s.Write("v", 0, []byte("world")) // 写时复制，s1 仍持有旧物理块

blocks, _ := s.Diff("s1", "v")       // 只比较物理块号 -> [0]
```

## 测试

```bash
go vet ./...
go test -race ./...
```

测试覆盖：题目给定的完整推演序列、逆序删除快照的空洞遮蔽边界、全部错误路径不写日志、
三个可注入崩溃点（含「并入第一个子层后、第二个子层之前」）的幂等重做、日志撕裂/中间
损坏/版本兼容（v1 无克隆记录仍可读）、Diff 语义，以及共享与复制两种合并方案的具体输入
对比。设计、恢复协议与复杂度分析见 [DESIGN.md](DESIGN.md)。
