package main

import (
	"fmt"
	"math"
	"sort"
)

const TimeoutMs = 30000.0

type Event struct {
	T       float64 `json:"t"`
	Type    string  `json:"type"`
	Service string  `json:"service"`
	Detail  string  `json:"detail"`
}

// SimResult 固定步长模拟的输出:所有曲线都按字节统计
type SimResult struct {
	T          []float64
	BwUsed     []float64
	DiskUsedGB []float64
	LatencyMs  map[string][]float64
	Events     []Event
	Crashes    map[string]int
	DumpsDone  int
	FullDumps  int
	DebugAvg   float64
	DeadAt     float64 // -1 = 机器存活
	PeakDiskGB float64
	SLOViolPct map[string]float64
	P99Ms      map[string]float64
	UptimePct  map[string]float64
}

// Run 固定 0.25s 步长逐字节模拟。
// 带宽模型:所有写者(日志 + 转储)提出需求,总需求超过磁盘带宽时按比例压缩。
// 日志写不进去会积压(backlog),积压折算成接口延迟 —— 这就是"日志写不进去,接口全卡住"。
func Run(m *Machine, pol RestartPolicy, cfg DumpConfig, dur float64) *SimResult {
	const dt = 0.25
	m.reset()
	res := &SimResult{
		LatencyMs:  map[string][]float64{},
		Crashes:    map[string]int{},
		SLOViolPct: map[string]float64{},
		P99Ms:      map[string]float64{},
		UptimePct:  map[string]float64{},
		DeadAt:     -1,
	}
	debugSum, debugN := 0.0, 0
	backlog := map[*Service]float64{}
	upSamples := map[*Service]int{}
	violSamples := map[*Service]int{}
	latAll := map[*Service][]float64{}
	nextSample := 0.0
	totalSamples := 0

	for t := 0.0; t <= dur+1e-9; t += dt {
		if !m.dead {
			// 1. 崩溃与重启
			for _, s := range m.Services {
				cs := s.Crash
				if cs == nil {
					continue
				}
				if s.running {
					doCrash := false
					if !s.crashedOnce {
						doCrash = t >= cs.FirstAtS
					} else if cs.Recurring && t-s.upSince >= cs.UptimeS && (cs.FixAtS <= 0 || t < cs.FixAtS) {
						doCrash = true
					}
					if doCrash {
						s.crashedOnce = true
						s.running = false
						s.crashCount++
						s.restartAt = t + pol.Delay(s.crashCount)
						res.Crashes[s.Name]++
						res.Events = append(res.Events, Event{t, "crash", s.Name,
							fmt.Sprintf("第%d次崩溃,%.0fs后拉起", s.crashCount, pol.Delay(s.crashCount))})
						plan := planDump(cfg, s, s.crashCount, m.DiskCapGB-m.diskUsedGB)
						debugSum += plan.DebugScore
						debugN++
						m.dumps = append(m.dumps, &Dump{Svc: s, RemainingMB: plan.WriteMB, SizeMB: plan.WriteMB, WriteCapMBps: plan.CapMBps, Summary: plan.Summary})
						et := "dump_start"
						if plan.Summary {
							et = "summary_dump"
						}
						res.Events = append(res.Events, Event{t, et, s.Name, plan.Desc})
					}
				} else if s.crashedOnce && t >= s.restartAt {
					s.running = true
					s.upSince = t
					res.Events = append(res.Events, Event{t, "restart", s.Name, "服务拉起"})
				}
			}

			// 2. 带宽分配:日志(含积压补写) + 转储 抢磁盘带宽
			type lw struct {
				s      *Service
				demand float64
			}
			var logs []lw
			demand := 0.0
			for _, s := range m.Services {
				if !s.running {
					continue
				}
				// 补写积压的胃口是有限的:按 10s 排空的目标提需求
				d := s.LogMBps + backlog[s]/10.0
				logs = append(logs, lw{s, d})
				demand += d
			}
			dumpDemands := make([]float64, len(m.dumps))
			for i, d := range m.dumps {
				dd := m.BwMBps // 转储是贪婪的:能给多少吃多少
				if d.WriteCapMBps > 0 && d.WriteCapMBps < dd {
					dd = d.WriteCapMBps
				}
				dumpDemands[i] = dd
				demand += dd
			}
			scale := 1.0
			if demand > m.BwMBps {
				scale = m.BwMBps / demand
			}

			// 3. 日志写盘,写不进去的进积压
			usedBw := 0.0
			logAlloc := map[*Service]float64{}
			for _, l := range logs {
				alloc := l.demand * scale
				logAlloc[l.s] = alloc
				written := alloc * dt
				backlog[l.s] += l.s.LogMBps*dt - written
				if backlog[l.s] < 0 {
					backlog[l.s] = 0
				}
				m.diskUsedGB += written / 1024
				usedBw += alloc
			}

			// 4. 转储写盘(按字节)
			var done []int
			for i, d := range m.dumps {
				alloc := dumpDemands[i] * scale
				w := alloc * dt
				if w > d.RemainingMB {
					w = d.RemainingMB
					alloc = w / dt
				}
				d.RemainingMB -= w
				m.diskUsedGB += w / 1024
				usedBw += alloc
				if d.RemainingMB <= 1e-9 {
					done = append(done, i)
				}
			}
			for k := len(done) - 1; k >= 0; k-- {
				i := done[k]
				d := m.dumps[i]
				m.dumps = append(m.dumps[:i], m.dumps[i+1:]...)
				res.DumpsDone++
				if d.SizeMB > 100 {
					res.FullDumps++
				}
				res.Events = append(res.Events, Event{t, "dump_end", d.Svc.Name,
					fmt.Sprintf("转储完成 %.1fGB", d.SizeMB/1024)})
				// 摘要体积小、是线索不是现场,不占全量转储的保留名额
				if !d.Summary {
					d.Svc.keptDumps = append(d.Svc.keptDumps, d.SizeMB)
				}
				if !d.Summary && cfg.MaxKeep > 0 && len(d.Svc.keptDumps) > cfg.MaxKeep {
					old := d.Svc.keptDumps[0]
					d.Svc.keptDumps = d.Svc.keptDumps[1:]
					m.diskUsedGB -= old / 1024
					res.Events = append(res.Events, Event{t, "dump_evict", d.Svc.Name,
						fmt.Sprintf("超过保留%d个,删除最旧 %.1fGB", cfg.MaxKeep, old/1024)})
				}
			}

			// 5. 延迟 = 基础延迟 + 日志积压折算的阻塞时间
			for _, l := range logs {
				lat := l.s.BaseLatencyMs + 1000*backlog[l.s]/math.Max(logAlloc[l.s], 0.05)
				if lat > TimeoutMs {
					lat = TimeoutMs
				}
				l.s.latency = lat
			}
			m.bwUsed = usedBw

			// 6. 磁盘写满 → 整机挂掉
			if m.diskUsedGB >= m.DiskCapGB {
				m.diskUsedGB = m.DiskCapGB
				m.dead = true
				m.deadAt = t
				res.DeadAt = t
				m.dumps = nil
				m.bwUsed = 0
				res.Events = append(res.Events, Event{t, "machine_dead", m.Name, "磁盘写满,整机不可用"})
			}
		} else {
			m.bwUsed = 0
		}

		// 7. 每秒采样
		if t+1e-9 >= nextSample {
			totalSamples++
			res.T = append(res.T, t)
			res.BwUsed = append(res.BwUsed, m.bwUsed)
			res.DiskUsedGB = append(res.DiskUsedGB, m.diskUsedGB)
			if m.diskUsedGB > res.PeakDiskGB {
				res.PeakDiskGB = m.diskUsedGB
			}
			for _, s := range m.Services {
				up := s.running && !m.dead
				lat := s.latency
				if !up {
					lat = TimeoutMs
				}
				res.LatencyMs[s.Name] = append(res.LatencyMs[s.Name], lat)
				latAll[s] = append(latAll[s], lat)
				if up {
					upSamples[s]++
				}
				if lat > s.SLOMs {
					violSamples[s]++
				}
			}
			nextSample += 1.0
		}
	}

	if debugN > 0 {
		res.DebugAvg = debugSum / float64(debugN)
	}
	for _, s := range m.Services {
		res.UptimePct[s.Name] = 100 * float64(upSamples[s]) / float64(totalSamples)
		res.SLOViolPct[s.Name] = 100 * float64(violSamples[s]) / float64(totalSamples)
		res.P99Ms[s.Name] = percentile(latAll[s], 99)
	}
	return res
}

func percentile(xs []float64, p float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	k := int(math.Ceil(p/100*float64(len(s)))) - 1
	if k < 0 {
		k = 0
	}
	return s[k]
}
