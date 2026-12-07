//go:build personal

// Package regexstats 是 personal 产物专用的正则专项统计 sink。
//
// 职责：把一条 `traffic search`/`traffic wait` 命令的正则编译尝试与命令终态写成
// `<HOME>/.w2x/go-v1/personal/regex/stats.ndjson` 里的一行。它不解析命令、不做过滤求值，也不决定
// 什么时候记一行——那是 traffic 命令层的端口（`traffic.RegexStatsRecorder`）。
//
// 安全边界（ADR 0014、ADR 0020 R39）：只写 filter 包给出的固定分类（字段、flags、outcome、
// construct）与命令终态，绝不写正则源码、过滤式原文、URL、Session ID、traffic ID、headers 或正文。
// 写失败一律吞掉：统计是尽力而为的诊断，不能改变命令输出和退出码。
//
// 本包只从带 `personal` 约束的文件里被 import（`cmd/w2x/spec_personal.go`），distribution 产物
// 既不链接它，也不会产生任何统计文件。
package regexstats

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"w2x/internal/buildinfo"
	trafficcmd "w2x/internal/commands/traffic"
	"w2x/internal/protocol"
	"w2x/internal/storage"
	"w2x/internal/traffic/filter"
)

const (
	// StatsFileName 是活动统计文件名。
	StatsFileName = "stats.ndjson"
	// PreviousStatsFileName 是轮转后的上一份文件名。
	PreviousStatsFileName = "stats.ndjson.1"
	// MaxFileBytes 是单个统计文件的字节上限（1 MiB）。
	//
	// 超过它就轮转并保留上一份，所以统计占用上限约 2 MiB：统计是长期低频追加的诊断事实，不能无界
	// 增长，也不值得为它建索引或数据库。
	MaxFileBytes = 1 << 20
	// timestampFormat 是记录里时间字段的固定格式（UTC 毫秒）。
	//
	// 与 capture 时间戳同一形状：字典序即时间序，汇总脚本不需要处理时区。
	timestampFormat = "2006-01-02T15:04:05.000Z"

	// recordTypeMeta 是文件首行的类型标记：它给出本文件的记录范围起点。
	recordTypeMeta = "meta"
	// recordTypeCommand 是命令级记录的类型标记。
	recordTypeCommand = "command"

	// terminalOK 表示命令成功结束。
	terminalOK = "ok"
	// terminalError 表示命令以某个稳定 category/code 结束。
	terminalError = "error"
)

// errNotRegularFile 表示统计路径上出现了不是普通文件的条目。
//
// 统计是尽力而为的写入，调用方（Flush）会吞掉它；区分这个错误只是为了让单测能确认“符号链接不会被
// 顺着写”。
var errNotRegularFile = errors.New("regexstats: stats path is not a regular file")

// Options 是构造一条命令记录器所需的稳定输入。
type Options struct {
	// Paths 是 `<HOME>/.w2x/go-v1` 的路径布局；本包只用 PersonalRegexDir()。
	Paths storage.Paths
	// Descriptor 是被执行的命令身份（`traffic.search/2`）。
	Descriptor protocol.Descriptor
	// Now 注入时钟；nil 表示 time.Now。测试用它固定时间戳。
	Now func() time.Time
	// Version 是写入记录的版本号；空表示 buildinfo.Version。
	Version string
	// Flavor 是写入记录的 flavor；空表示当前构建的 buildinfo.Flavor。
	Flavor string
	// MaxBytes 覆盖单个统计文件的字节上限；0 表示 MaxFileBytes。
	//
	// 生产必须留 0（1 MiB）。这个字段存在只为让轮转用例不必真的写满 1 MiB：每次追加都要打开文件，
	// 在慢速文件系统上写上千次会让用例本身成为负担，而轮转判定与上限的具体数值无关。
	MaxBytes int
}

// Recorder 是一条命令的正则专项统计记录器。
//
// 它只在命令的一个 goroutine 里被使用（编译一次、结束 flush 一次），内部仍加锁：filter 观察点与
// flush 分属编译路径和收尾路径，未来若引入并发编译也不会写出半条记录。
type Recorder struct {
	options Options

	mu      sync.Mutex
	events  []filter.RegexCompileEvent
	flushed bool
}

// New 构造一条命令的记录器。
//
// 构造函数不做任何 I/O：目录创建、轮转与写入全部发生在 Flush，因此“统计不可写”绝不会变成命令的
// 启动失败。Now/Version/Flavor 为空时补生产默认值。
func New(options Options) *Recorder {
	if options.Now == nil {
		options.Now = time.Now
	}
	if options.Version == "" {
		options.Version = buildinfo.Version
	}
	if options.Flavor == "" {
		options.Flavor = string(buildinfo.Flavor)
	}
	if options.MaxBytes <= 0 {
		options.MaxBytes = MaxFileBytes
	}
	return &Recorder{options: options}
}

// ObserveRegexCompile 记录一次正则编译尝试。
//
// 事件里只有字段、flags、结果类别与不支持的构造类别；正则源码不进入日志（ADR 0014），这里也不做
// 任何补充采集。
func (r *Recorder) ObserveRegexCompile(event filter.RegexCompileEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.flushed {
		// 命令已经收尾：迟到的编译事件无处归属，丢弃比写到另一条命令的记录里更安全。
		return
	}
	r.events = append(r.events, event)
}

// Flush 按命令终态写一行记录；重复调用被忽略。
//
// 写失败（目录不可写、磁盘满、路径上是符号链接等）不外传、不打印：命令的输出与退出码不受统计影响。
func (r *Recorder) Flush(terminal trafficcmd.RegexStatsTerminal) {
	record, ok := r.freeze(terminal)
	if !ok {
		return
	}
	_ = r.appendRecord(record)
}

// freeze 取出本次命令的事件快照并把记录器标成已写。
//
// 第二次调用返回 false：命令可能同时走到“成功收尾”和某个 defer 里，重复写会让分母被重复计数。
func (r *Recorder) freeze(terminal trafficcmd.RegexStatsTerminal) (commandRecord, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.flushed {
		return commandRecord{}, false
	}
	r.flushed = true
	events := r.events
	r.events = nil

	regexes := make([]regexRecord, 0, len(events))
	for _, event := range events {
		regexes = append(regexes, regexRecord{
			Field:     string(event.Field),
			Flags:     event.Flags,
			Outcome:   string(event.Outcome),
			Construct: event.Construct,
		})
	}
	record := commandRecord{
		RecordType: recordTypeCommand,
		Version:    r.options.Version,
		Flavor:     r.options.Flavor,
		Descriptor: descriptorID(r.options.Descriptor),
		// regexCount 就是本次真正发生的编译尝试次数：编译在第一个失败处停止，因此失败命令的这个数
		// 可能小于表达式里写的正则个数。分母口径见 docs/personal-regex-stats.md。
		RegexCount: len(regexes),
		Regexes:    regexes,
		Terminal:   terminalRecord{Status: terminalOK},
	}
	if !terminal.OK {
		record.Terminal.Status = terminalError
		record.Terminal.Category = string(terminal.Category)
		record.Terminal.Code = terminal.Code
	}
	return record, true
}

// descriptorID 把命令身份渲染成记录里的稳定字符串。
func descriptorID(descriptor protocol.Descriptor) string {
	if descriptor.ID == "" {
		// 装配异常时写出可识别的占位值，而不是一条看起来正常的空 descriptor。
		return "unknown/0"
	}
	return fmt.Sprintf("%s/%d", descriptor.ID, descriptor.DataVersion)
}

// commandRecord 是一条命令级统计记录。
//
// 字段顺序固定，写出的每一行都是完整的独立记录：读方可以按行流式汇总，不需要回到文件头取上下文。
type commandRecord struct {
	RecordType string         `json:"recordType"`
	At         string         `json:"at"`
	Version    string         `json:"version"`
	Flavor     string         `json:"flavor"`
	Descriptor string         `json:"descriptor"`
	RegexCount int            `json:"regexCount"`
	Regexes    []regexRecord  `json:"regexes"`
	Terminal   terminalRecord `json:"terminal"`
}

// regexRecord 是一个正则谓词的编译结果。
//
// Construct 永远写出（不是 unsupported 时是空串）：字段固定存在，汇总脚本不必区分“字段缺失”和
// “没有构造类别”。
type regexRecord struct {
	Field     string `json:"field"`
	Flags     string `json:"flags"`
	Outcome   string `json:"outcome"`
	Construct string `json:"construct"`
}

// terminalRecord 是命令终态：成功，或稳定 category/code（含求值超时与取消）。
type terminalRecord struct {
	Status   string `json:"status"`
	Category string `json:"category,omitempty"`
	Code     string `json:"code,omitempty"`
}

// metaRecord 是统计文件的第一行，给出本文件的记录范围起点。
//
// 轮转后新文件会重新写一行自己的 meta：只有这样才能说明“这份统计覆盖的是从什么时候开始的命令”，
// 汇总时不会把上一份文件的范围当成本文件的起点。
type metaRecord struct {
	RecordType string `json:"recordType"`
	Since      string `json:"since"`
	Version    string `json:"version"`
	Flavor     string `json:"flavor"`
}

// appendRecord 把一条命令记录追加到活动统计文件，必要时先轮转。
func (r *Recorder) appendRecord(record commandRecord) error {
	paths := r.options.Paths
	if err := ensureStatsDirectory(paths); err != nil {
		return err
	}
	// 一次写入只取一次时钟：本行记录的 at 与本文件 meta 的 since 必须是同一个时间点，否则新文件会
	// 出现「记录早于统计开始」这种自相矛盾的范围。
	at := r.options.Now().UTC()
	record.At = at.Format(timestampFormat)
	line, err := json.Marshal(record)
	if err != nil {
		return err
	}
	line = append(line, '\n')

	directory := paths.PersonalRegexDir()
	active := filepath.Join(directory, StatsFileName)
	previous := filepath.Join(directory, PreviousStatsFileName)

	size, err := activeSize(active)
	if err != nil {
		return err
	}
	if size > 0 && size+int64(len(line)) > int64(r.options.MaxBytes) {
		// 轮转保留上一份：rename 是原子的，读方不会看到半个文件。并发命令可能各自轮转一次，最坏
		// 结果是上一份被后一轮转覆盖、丢掉少量记录；统计是尽力而为的事实，为此加锁会让一个被
		// kill -9 的命令把其他命令的统计一起挡住。
		if err := os.Rename(active, previous); err != nil {
			return err
		}
		size = 0
	}

	file, err := os.OpenFile(active, os.O_WRONLY|os.O_CREATE|os.O_APPEND, storage.PrivateFileMode)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	opened, err := file.Stat()
	if err != nil {
		return err
	}
	if !opened.Mode().IsRegular() {
		return errNotRegularFile
	}
	// umask 可能让新建文件不是 0600，而 personal 目录里的文件一律收敛到 0600；chmod 落在已打开的
	// fd 上，不按路径二次查找。
	if opened.Mode().Perm() != storage.PrivateFileMode {
		if err := file.Chmod(storage.PrivateFileMode); err != nil {
			return err
		}
	}
	if size == 0 {
		meta, err := json.Marshal(metaRecord{
			RecordType: recordTypeMeta,
			Since:      at.Format(timestampFormat),
			Version:    r.options.Version,
			Flavor:     r.options.Flavor,
		})
		if err != nil {
			return err
		}
		if _, err := file.Write(append(meta, '\n')); err != nil {
			return err
		}
	}
	// 整行一次 write + O_APPEND 是并发安全的理由：POSIX 保证 O_APPEND 下每次 write 的“定位到文件
	// 末尾并写入”是原子的，多进程并发 flush 时不会互相插入半行。因此这里不需要锁，也不会留下被
	// 某个崩溃命令持有的锁文件。
	//
	// 代价是读取方必须容忍最后一行可能不完整（进程在 write 中途被 kill -9 时）：按行解析并跳过
	// 解析失败的行即可。这种命令本身也不会写出记录（见 docs/personal-regex-stats.md）。
	_, err = file.Write(line)
	return err
}

// activeSize 返回活动统计文件的当前字节数；不存在返回 0。
//
// 路径上出现符号链接或非普通文件时拒绝写入：personal 目录被替换（或被软链到别处）时，宁可放弃本次
// 统计，也不要顺着链接写到别的文件里。
func activeSize(path string) (int64, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return 0, errNotRegularFile
	}
	return info.Size(), nil
}

// ensureStatsDirectory 逐级创建并校验 personal 统计目录（0700）。
//
// 不能只用 os.MkdirAll：personal 目录可能是第一次写入才出现，逐级走 storage 的 owned 目录原语才能
// 保证每级都是真实目录且权限收敛为 0700，而不是跟随已存在的符号链接。
func ensureStatsDirectory(paths storage.Paths) error {
	if err := paths.EnsureRoot(); err != nil {
		return err
	}
	if err := storage.EnsurePrivateChildDirectory(paths.PersonalRoot()); err != nil {
		return err
	}
	return storage.EnsurePrivateChildDirectory(paths.PersonalRegexDir())
}

// NewFactory 用给定的 HOME 来源构造 personal 的正则统计工厂。
//
// 路径在每次命令开始时才解析，不在装配时固化：HOME 是进程环境事实，装配期取值会让同一进程内改了
// HOME 的场景（验收脚本、测试）写到错误的位置。home 解析失败时返回 nil 记录器——统计失败不能影响
// 命令，也不需要为此新增错误码。
func NewFactory(forHome func() (string, error)) trafficcmd.RegexStatsFactory {
	return func(descriptor protocol.Descriptor) trafficcmd.RegexStatsRecorder {
		if forHome == nil {
			return nil
		}
		home, err := forHome()
		if err != nil || home == "" {
			return nil
		}
		paths, err := storage.NewPaths(home)
		if err != nil {
			return nil
		}
		return New(Options{Paths: paths, Descriptor: descriptor})
	}
}

// DefaultFactory 用进程 HOME 与构建期版本/flavor 构造生产工厂。
func DefaultFactory() trafficcmd.RegexStatsFactory { return NewFactory(os.UserHomeDir) }
