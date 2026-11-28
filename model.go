package main

import "fmt"

// MemSegment 一类内存:占比 + 压缩比(不同类型压缩效果不同)
type MemSegment struct {
	Name          string
	Frac          float64
	CompressRatio float64
}

// DumpConfig 转储策略
type DumpConfig struct {
	Label           string
	Types           map[string]bool // 只写这些内存类型;nil = 全量
	Compress        bool            // 边写边压缩
	MaxKeep         int             // 每个服务最多保留几个转储;0 = 不限
	TruncateMB      float64         // 单个转储超过该大小即截断;0 = 不截断
	SummaryAfterN   int             // 同一服务第 N 次崩溃之后只写摘要;0 = 不降级
	SummaryMB       float64         // 摘要大小
	ReserveGB       float64         // 磁盘剩余低于该值时只写摘要
	CompressOutMBps float64         // 压缩模式下压缩后字节的写出速度上限(CPU 瓶颈)
}

// RestartPolicy 重启策略:delay = BaseDelayS * BackoffFactor^(n-1),封顶 MaxDelayS
type RestartPolicy struct {
	Label         string
	BaseDelayS    float64
	BackoffFactor float64
	MaxDelayS     float64
}

func (p RestartPolicy) Delay(crashCount int) float64 {
	d := p.BaseDelayS
	for i := 1; i < crashCount; i++ {
		d *= p.BackoffFactor
	}
	if p.MaxDelayS > 0 && d > p.MaxDelayS {
		d = p.MaxDelayS
	}
	return d
}

// CrashSpec 崩溃模式
type CrashSpec struct {
	FirstAtS  float64 // 首次崩溃时刻
	Recurring bool    // 是否反复崩(问题未修复前每次拉起后还会再崩)
	UptimeS   float64 // 反复崩:拉起后运行这么久再次崩溃
	FixAtS    float64 // 修复发布时刻,之后不再崩;0 = 永不修复
	FaultSeg  string  // 故障现场所在的内存类型(决定转储能不能查问题)
}

type Service struct {
	Name          string
	MemMB         float64
	Segments      []MemSegment
	LogMBps       float64 // 正常日志写盘速率
	BaseLatencyMs float64
	SLOMs         float64
	Crash         *CrashSpec // nil = 不崩

	// runtime
	running     bool
	upSince     float64
	crashCount  int
	crashedOnce bool
	restartAt   float64
	logDiskGB   float64
	latency     float64
	keptDumps   []float64 // 已保留转储的大小(MB)
}

type Dump struct {
	Svc          *Service
	RemainingMB  float64
	SizeMB       float64
	WriteCapMBps float64 // 0 = 只受磁盘带宽限制
	Summary      bool    // 摘要转储:体积小,不占保留名额
}

type Machine struct {
	Name      string
	BwMBps    float64 // 磁盘总带宽
	DiskCapGB float64
	Services  []*Service

	diskUsedGB float64
	dumps      []*Dump
	dead       bool
	deadAt     float64
	bwUsed     float64
}

// reset 把所有运行时状态归零,让同一台机器可以被模拟/推演重复使用
func (m *Machine) reset() {
	m.diskUsedGB = 0
	m.dumps = nil
	m.dead = false
	m.deadAt = 0
	m.bwUsed = 0
	for _, s := range m.Services {
		s.running = true
		s.upSince = 0
		s.crashCount = 0
		s.crashedOnce = false
		s.restartAt = 0
		s.logDiskGB = 0
		s.latency = s.BaseLatencyMs
		s.keptDumps = nil
	}
}

// DumpPlan 一次崩溃产生的转储计划
type DumpPlan struct {
	Summary    bool
	WriteMB    float64
	CapMBps    float64
	DebugScore float64 // 1.0=故障类型完整写入 0.3=只有摘要 0.2=故障类型缺失/被截断
	Desc       string
}

// planDump 根据配置和崩溃次数决定这次写什么
func planDump(cfg DumpConfig, s *Service, crashCount int, freeGB float64) DumpPlan {
	summaryMB := cfg.SummaryMB
	if summaryMB == 0 {
		summaryMB = 50
	}
	if cfg.SummaryAfterN > 0 && crashCount > cfg.SummaryAfterN {
		return DumpPlan{Summary: true, WriteMB: summaryMB, DebugScore: 0.3,
			Desc: fmt.Sprintf("摘要 %.0fMB(第%d次崩溃,降级)", summaryMB, crashCount)}
	}
	if cfg.ReserveGB > 0 && freeGB < cfg.ReserveGB {
		return DumpPlan{Summary: true, WriteMB: summaryMB, DebugScore: 0.3,
			Desc: fmt.Sprintf("摘要 %.0fMB(磁盘余量%.1fGB低于预留%.0fGB)", summaryMB, freeGB, cfg.ReserveGB)}
	}
	write := 0.0
	faultOK := false
	truncated := false
	var included []string
	for _, seg := range s.Segments {
		if cfg.Types != nil && !cfg.Types[seg.Name] {
			continue
		}
		sz := s.MemMB * seg.Frac
		if cfg.Compress {
			sz *= seg.CompressRatio
		}
		included = append(included, seg.Name)
		if cfg.TruncateMB > 0 && write+sz > cfg.TruncateMB {
			write = cfg.TruncateMB
			truncated = true // 截断发生在该段内部,该段不完整
			break
		}
		write += sz
		if s.Crash != nil && seg.Name == s.Crash.FaultSeg {
			faultOK = true
		}
	}
	score := 0.2
	if faultOK {
		score = 1.0
	}
	capMBps := 0.0
	if cfg.Compress {
		capMBps = cfg.CompressOutMBps
	}
	desc := fmt.Sprintf("转储 %v %.1fGB", included, write/1024)
	if cfg.Compress {
		desc += "(压缩)"
	}
	if truncated {
		desc += "(已截断)"
	}
	return DumpPlan{WriteMB: write, CapMBps: capMBps, DebugScore: score, Desc: desc}
}
