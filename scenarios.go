package main

import (
	"fmt"
	"strings"
)

// ---------- 场景数据结构 ----------

type SvcSeries struct {
	Name      string    `json:"name"`
	SLOMs     float64   `json:"sloMs"`
	LatencyMs []float64 `json:"latencyMs"`
}

type RunOutput struct {
	Label      string      `json:"label"`
	Machine    string      `json:"machine"`
	BwCapMBps  float64     `json:"bwCapMBps"`
	DiskCapGB  float64     `json:"diskCapGB"`
	T          []float64   `json:"t"`
	BwUsed     []float64   `json:"bwUsed"`
	DiskUsedGB []float64   `json:"diskUsedGB"`
	PredDiskGB []float64   `json:"predDiskGB"`
	MaxDevGB   float64     `json:"maxDevGB"`
	Services   []SvcSeries `json:"services"`
	Events     []Event     `json:"events"`
	Metrics    [][2]string `json:"metrics"`
}

type ScenarioResult struct {
	Name        string       `json:"name"`
	Title       string       `json:"title"`
	Description string       `json:"description"`
	Duration    float64      `json:"duration"`
	Runs        []*RunOutput `json:"runs"`
	Headers     []string     `json:"headers,omitempty"`
	Rows        [][]string   `json:"rows,omitempty"`
	Notes       []string     `json:"notes"`
}

// ---------- 机器 / 服务定义 ----------

func segsBig() []MemSegment {
	return []MemSegment{
		{"heap", 0.55, 0.30},
		{"offheap", 0.20, 0.50},
		{"code", 0.10, 0.60},
		{"stack", 0.05, 0.20},
		{"other", 0.10, 0.40},
	}
}

func segsSmall() []MemSegment {
	return []MemSegment{
		{"heap", 0.60, 0.30},
		{"offheap", 0.15, 0.50},
		{"code", 0.15, 0.60},
		{"stack", 0.10, 0.20},
	}
}

// stormMachine 上周出事的那台机器:一个 16GB 反复崩的大服务 + 三个无辜的小服务
func stormMachine() *Machine {
	return &Machine{
		Name: "M1", BwMBps: 400, DiskCapGB: 500,
		Services: []*Service{
			{Name: "svc-a", MemMB: 16384, Segments: segsBig(), LogMBps: 25, BaseLatencyMs: 30, SLOMs: 500,
				Crash: &CrashSpec{FirstAtS: 10, Recurring: true, UptimeS: 15, FixAtS: 600, FaultSeg: "heap"}},
			{Name: "svc-b", MemMB: 1024, Segments: segsSmall(), LogMBps: 15, BaseLatencyMs: 20, SLOMs: 200},
			{Name: "svc-c", MemMB: 2048, Segments: segsSmall(), LogMBps: 10, BaseLatencyMs: 25, SLOMs: 300},
			{Name: "svc-d", MemMB: 512, Segments: segsSmall(), LogMBps: 5, BaseLatencyMs: 15, SLOMs: 200},
		},
	}
}

// oneShotMachine 第二台机器:8GB 服务只崩一次
func oneShotMachine() *Machine {
	return &Machine{
		Name: "M2", BwMBps: 300, DiskCapGB: 300,
		Services: []*Service{
			{Name: "svc-e", MemMB: 8192, Segments: segsBig(), LogMBps: 20, BaseLatencyMs: 30, SLOMs: 500,
				Crash: &CrashSpec{FirstAtS: 30, Recurring: false, FaultSeg: "heap"}},
			{Name: "svc-f", MemMB: 1024, Segments: segsSmall(), LogMBps: 10, BaseLatencyMs: 20, SLOMs: 200},
		},
	}
}

// ---------- 场景运行 ----------

func runOne(label string, m *Machine, pol RestartPolicy, cfg DumpConfig, dur float64) *RunOutput {
	sim := Run(m, pol, cfg, dur)
	_, pred := PredictDisk(m2(m), pol, cfg, dur, 1.0)
	out := &RunOutput{
		Label: label, Machine: m.Name, BwCapMBps: m.BwMBps, DiskCapGB: m.DiskCapGB,
		T: sim.T, BwUsed: sim.BwUsed, DiskUsedGB: sim.DiskUsedGB,
		PredDiskGB: pred, MaxDevGB: MaxDeviation(sim.DiskUsedGB, pred),
		Events: sim.Events,
	}
	for _, s := range m.Services {
		out.Services = append(out.Services, SvcSeries{Name: s.Name, SLOMs: s.SLOMs, LatencyMs: sim.LatencyMs[s.Name]})
	}
	out.Metrics = [][2]string{
		{"崩溃次数", fmt.Sprint(sumCrashes(sim))},
		{"转储完成(全量)", fmt.Sprintf("%d(%d)", sim.DumpsDone, sim.FullDumps)},
		{"磁盘峰值 GB", fmt.Sprintf("%.1f / %.0f", sim.PeakDiskGB, m.DiskCapGB)},
		{"机器状态", deadStr(sim)},
		{"可调试性平均分", fmt.Sprintf("%.2f", sim.DebugAvg)},
	}
	for _, s := range m.Services {
		out.Metrics = append(out.Metrics,
			[2]string{fmt.Sprintf("%s p99延迟", s.Name), fmt.Sprintf("%.0fms (SLO %.0fms, 超标 %.1f%%)", sim.P99Ms[s.Name], s.SLOMs, sim.SLOViolPct[s.Name])})
	}
	out.Metrics = append(out.Metrics, [2]string{"推演vs模拟 磁盘曲线最大偏差", fmt.Sprintf("%.3f GB", out.MaxDevGB)})
	simCache[out] = sim
	return out
}

// 推演器只读机器的静态配置,但保险起见给它一份归零的运行时状态
func m2(m *Machine) *Machine {
	cp := *m
	cp.Services = make([]*Service, len(m.Services))
	for i, s := range m.Services {
		s2 := *s
		cp.Services[i] = &s2
	}
	cp.reset()
	return &cp
}

var simCache = map[*RunOutput]*SimResult{}

func sumCrashes(s *SimResult) int {
	n := 0
	for _, c := range s.Crashes {
		n += c
	}
	return n
}

func deadStr(s *SimResult) string {
	if s.DeadAt >= 0 {
		return fmt.Sprintf("t=%.0fs 整机挂掉", s.DeadAt)
	}
	return "存活"
}

func firstViol(sim *SimResult, svc string, slo float64) float64 {
	for i, lat := range sim.LatencyMs[svc] {
		if lat > slo {
			return sim.T[i]
		}
	}
	return -1
}

func yesNo(ok bool, yes, no string) string {
	if ok {
		return yes
	}
	return no
}

// ---------- s1: 崩溃风暴基线 ----------

func scenarioS1() *ScenarioResult {
	cfg := DumpConfig{Label: "全量/不压缩/不限个数/不截断"}
	pol := RestartPolicy{Label: "固定2s拉起", BaseDelayS: 2, BackoffFactor: 1, MaxDelayS: 2}
	dur := 1600.0

	r1 := runOne("M1: 16GB服务反复崩", stormMachine(), pol, cfg, dur)
	r2 := runOne("M2: 8GB服务只崩一次", oneShotMachine(), pol, cfg, dur)

	sim1 := simCache[r1]
	notes := []string{}
	if t := firstViol(sim1, "svc-b", 200); t >= 0 {
		notes = append(notes, fmt.Sprintf("svc-b 在 t=%.0fs 首次超过SLO(200ms) —— 第一次转储开始写盘后 %.0f 秒,日志开始积压", t, t-10))
	}
	if sim1.DeadAt >= 0 {
		notes = append(notes, fmt.Sprintf("t=600s 修复发布后崩溃停止,但已排队的转储继续写盘,机器仍在 t=%.0fs 磁盘写满挂掉", sim1.DeadAt))
	}
	notes = append(notes, "M2 只崩一次:写一个 8GB 全量转储,期间 svc-f 延迟短暂升高,机器无恙 —— 单次崩溃不可怕,可怕的是反复崩+无限保留")

	return &ScenarioResult{
		Name: "s1", Title: "场景1 · 崩溃风暴:磁盘带宽和空间随时间的变化", Duration: dur,
		Description: "上周事故的复现:svc-a(16GB)从 t=10s 开始反复崩溃,每次全量转储 16GB 不压缩、不限个数,固定 2s 拉起,t=600s 修复发布。M1 带宽 400MB/s、磁盘 500GB;M2 上 svc-e(8GB)只崩一次作对照。",
		Runs:        []*RunOutput{r1, r2}, Notes: notes,
	}
}

// ---------- s2: 转储配置对比 ----------

func scenarioS2() *ScenarioResult {
	pol := RestartPolicy{Label: "固定2s拉起", BaseDelayS: 2, BackoffFactor: 1, MaxDelayS: 2}
	dur := 1600.0
	cfgs := []DumpConfig{
		{Label: "①全量/不压缩/不限个数"},
		{Label: "②只写heap+stack", Types: map[string]bool{"heap": true, "stack": true}},
		{Label: "③heap+stack+压缩", Types: map[string]bool{"heap": true, "stack": true}, Compress: true, CompressOutMBps: 250},
		{Label: "④heap+stack+压缩+截断2GB", Types: map[string]bool{"heap": true, "stack": true}, Compress: true, CompressOutMBps: 250, TruncateMB: 2048},
		{Label: "⑤heap+stack+压缩+截断4GB+留2个", Types: map[string]bool{"heap": true, "stack": true}, Compress: true, CompressOutMBps: 250, TruncateMB: 4096, MaxKeep: 2},
	}
	res := &ScenarioResult{
		Name: "s2", Title: "场景2 · 转储配置对比:能不能查问题 vs 对机器的影响", Duration: dur,
		Description: "同一场崩溃风暴,只改转储配置。故障现场在 heap 里:heap 完整写入才算能查问题(1.0),只有摘要 0.3,heap 缺失或被截断 0.2。svc-a 全量 16GB;heap+stack 约 9.6GB,压缩后约 2.8GB。",
	}
	res.Headers = []string{"配置", "转储完成(全量)", "磁盘峰值GB", "机器", "可调试性", "svc-b p99", "svc-b 超标时间"}
	for _, cfg := range cfgs {
		r := runOne(cfg.Label, stormMachine(), pol, cfg, dur)
		sim := simCache[r]
		res.Runs = append(res.Runs, r)
		res.Rows = append(res.Rows, []string{
			cfg.Label,
			fmt.Sprintf("%d(%d)", sim.DumpsDone, sim.FullDumps),
			fmt.Sprintf("%.0f/500", sim.PeakDiskGB),
			deadStr(sim),
			fmt.Sprintf("%.2f", sim.DebugAvg),
			fmt.Sprintf("%.0fms", sim.P99Ms["svc-b"]),
			fmt.Sprintf("%.0f%%", sim.SLOViolPct["svc-b"]),
		})
	}
	res.Notes = []string{
		"① 就是上周的配置:机器必挂",
		"② 砍掉了 offheap/code/other,单次从 16GB→9.6GB,磁盘勉强撑住,但写盘不减速,svc-b 全程超时",
		"③ 压缩后单次 2.8GB,且压缩写出限速 250MB/s 给日志留了带宽,svc-b 延迟基本正常,可调试性 1.0",
		"④ 截断 2GB 把 heap 切掉了一半 —— 磁盘好看了,但故障现场没了,查不了问题(0.2),这是错误省法",
		"⑤ 截断 4GB 不碰 heap(压缩后总共才 2.8GB),留 2 个让磁盘占用封顶 —— 既能查问题,机器也无感",
	}
	return res
}

// ---------- s3: 重启策略 × 转储降级 ----------

func scenarioS3() *ScenarioResult {
	dur := 1600.0
	base := DumpConfig{Types: map[string]bool{"heap": true, "stack": true}, Compress: true, CompressOutMBps: 250, MaxKeep: 3}
	type combo struct {
		pol RestartPolicy
		cfg DumpConfig
	}
	c2 := base
	c2.SummaryAfterN = 2
	c2.SummaryMB = 50
	combos := []combo{
		{RestartPolicy{Label: "①立即拉起(0.5s)", BaseDelayS: 0.5, BackoffFactor: 1, MaxDelayS: 0.5}, base},
		{RestartPolicy{Label: "②指数退避 2s×3 封顶120s", BaseDelayS: 2, BackoffFactor: 3, MaxDelayS: 120}, base},
		{RestartPolicy{Label: "③退避+第2次后只写摘要", BaseDelayS: 2, BackoffFactor: 3, MaxDelayS: 120}, c2},
	}
	res := &ScenarioResult{
		Name: "s3", Title: "场景3 · 重启策略与转储配合", Duration: dur,
		Description: "转储配置统一为 heap+stack+压缩+留3个,只改重启策略。崩溃越频繁转储越多;退避拉长拉起间隔可以直接减少崩溃次数;连续崩溃时第 N 次以后降级为摘要(50MB,含栈和日志尾部),既留线索又不浪费磁盘。",
	}
	res.Headers = []string{"策略", "崩溃次数", "转储(全量)", "磁盘峰值GB", "svc-a可用率", "可调试性", "机器"}
	for _, c := range combos {
		r := runOne(c.pol.Label, stormMachine(), c.pol, c.cfg, dur)
		sim := simCache[r]
		res.Runs = append(res.Runs, r)
		res.Rows = append(res.Rows, []string{
			c.pol.Label,
			fmt.Sprint(sim.Crashes["svc-a"]),
			fmt.Sprintf("%d(%d)", sim.DumpsDone, sim.FullDumps),
			fmt.Sprintf("%.1f", sim.PeakDiskGB),
			fmt.Sprintf("%.1f%%", sim.UptimePct["svc-a"]),
			fmt.Sprintf("%.2f", sim.DebugAvg),
			deadStr(sim),
		})
	}
	res.Notes = []string{
		"① 立即拉起 = 崩溃风暴放大器:600s 内崩了最多次,转储也最多",
		"② 退避把崩溃次数压到个位数:问题没修复前,拉得越勤崩得越勤,拉长间隔是最便宜的止血",
		"③ 前 2 次全量转储足够定位问题,之后每次只写 50MB 摘要 —— 磁盘几乎零增长,可调试性损失很小",
	}
	return res
}

// ---------- s4: 重放上周,验证目标配置 ----------

func scenarioS4() *ScenarioResult {
	pol := RestartPolicy{Label: "退避 2s×3 封顶120s", BaseDelayS: 2, BackoffFactor: 3, MaxDelayS: 120}
	cfg := DumpConfig{
		Label:    "目标配置",
		Types:    map[string]bool{"heap": true, "stack": true},
		Compress: true, CompressOutMBps: 250,
		TruncateMB:    4096,
		MaxKeep:       2,
		ReserveGB:     15,
		SummaryAfterN: 3, SummaryMB: 50,
	}
	dur := 1600.0
	r := runOne("M1: 目标配置重放", stormMachine(), pol, cfg, dur)
	sim := simCache[r]

	type check struct {
		name string
		pass bool
		got  string
		want string
	}
	latOK := true
	for _, s := range []string{"svc-b", "svc-c", "svc-d"} {
		if sim.P99Ms[s] > 300 {
			latOK = false
		}
	}
	checks := []check{
		{"机器不能挂", sim.DeadAt < 0, deadStr(sim), "存活"},
		{"同机服务 p99 ≤ 300ms", latOK, fmt.Sprintf("b=%.0f c=%.0f d=%.0f ms", sim.P99Ms["svc-b"], sim.P99Ms["svc-c"], sim.P99Ms["svc-d"]), "≤300ms"},
		{"至少留 2 个全量转储可查问题", sim.FullDumps >= 2, fmt.Sprintf("%d 个", sim.FullDumps), "≥2"},
		{"磁盘峰值 ≤ 150GB", sim.PeakDiskGB <= 150, fmt.Sprintf("%.1f GB", sim.PeakDiskGB), "≤150GB"},
	}
	allPass := true
	res := &ScenarioResult{
		Name: "s4", Title: "场景4 · 用目标配置重放上周那次崩溃", Duration: dur,
		Description: "目标配置:只写 heap+stack、边写边压缩(限速250MB/s)、单个截断4GB、每服务最多留2个、磁盘余量低于15GB只写摘要、第3次崩溃起只写摘要、重启指数退避 2s×3 封顶120s。",
		Runs:        []*RunOutput{r},
	}
	res.Headers = []string{"验收项", "结果", "实际", "要求"}
	for _, c := range checks {
		if !c.pass {
			allPass = false
		}
		res.Rows = append(res.Rows, []string{c.name, yesNo(c.pass, "✅ PASS", "❌ FAIL"), c.got, c.want})
	}
	if allPass {
		res.Notes = append(res.Notes, "全部验收通过:同样的崩溃风暴下机器存活,同机服务延迟在范围内,前几次崩溃的完整转储足够定位问题")
	} else {
		res.Notes = append(res.Notes, "存在未通过的验收项,需要调整配置")
	}
	return res
}

// ---------- 入口 ----------

func RunScenario(name string) *ScenarioResult {
	switch name {
	case "s1":
		return scenarioS1()
	case "s2":
		return scenarioS2()
	case "s3":
		return scenarioS3()
	case "s4":
		return scenarioS4()
	}
	return nil
}

func (r *ScenarioResult) TextSummary() string {
	var b strings.Builder
	fmt.Fprintf(&b, "\n========== %s ==========\n%s\n", r.Title, r.Description)
	for _, run := range r.Runs {
		fmt.Fprintf(&b, "\n--- [%s] %s ---\n", run.Machine, run.Label)
		for _, m := range run.Metrics {
			if m[0] == "_sim" {
				continue
			}
			fmt.Fprintf(&b, "  %-28s %s\n", m[0], m[1])
		}
	}
	if len(r.Headers) > 0 {
		b.WriteString("\n" + strings.Join(r.Headers, " | ") + "\n")
		for _, row := range r.Rows {
			b.WriteString(strings.Join(row, " | ") + "\n")
		}
	}
	for _, n := range r.Notes {
		b.WriteString("  • " + n + "\n")
	}
	return b.String()
}
