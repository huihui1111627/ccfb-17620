package main

// predict.go —— 推演器:连续时间、事件驱动,按"速率 × 时长"解析积分,
// 不做逐字节统计。它和 engine.go 的固定步长字节模拟是两套独立实现,
// 最后逐秒对比磁盘占用曲线,验证推演和模拟一致。

type pSvc struct {
	running     bool
	upSince     float64
	restartAt   float64
	crashCount  int
	crashedOnce bool
	kept        []float64
}

type pDump struct {
	svcIdx    int
	remaining float64
	sizeMB    float64
	capMBps   float64
	summary   bool
}

// PredictDisk 推演磁盘占用曲线,按 sampleDt 采样返回
func PredictDisk(m *Machine, pol RestartPolicy, cfg DumpConfig, dur, sampleDt float64) (ts, disk []float64) {
	svcs := make([]pSvc, len(m.Services))
	for i := range svcs {
		svcs[i] = pSvc{running: true}
	}
	var dumps []pDump
	used := 0.0
	t := 0.0
	dead := false
	nextSample := 0.0

	dumpDemand := func(d pDump) float64 {
		dd := m.BwMBps
		if d.capMBps > 0 && d.capMBps < dd {
			dd = d.capMBps
		}
		return dd
	}

	for t < dur-1e-9 && !dead {
		// 当前阶段的写盘速率(分段恒定)。
		// 日志按生成速率写:争抢中日志会短暂积压,但稳态下恰好以生成速率排空,
		// 转储吃剩余带宽 —— 与固定步长模拟的稳态一致。
		logRate := 0.0
		for i, s := range m.Services {
			if svcs[i].running {
				logRate += s.LogMBps
			}
		}
		if logRate > m.BwMBps {
			logRate = m.BwMBps
		}
		dumpTotal := 0.0
		for _, d := range dumps {
			dumpTotal += dumpDemand(d)
		}
		dumpScale := 1.0
		if logRate+dumpTotal > m.BwMBps {
			dumpScale = (m.BwMBps - logRate) / dumpTotal
		}
		rate := logRate + dumpTotal*dumpScale // 总写盘速率 MB/s

		// 下一个事件:崩溃 / 重启 / 某个转储写完 / 磁盘写满 / 结束
		te := dur
		for i, s := range m.Services {
			cs := s.Crash
			if cs == nil {
				continue
			}
			st := &svcs[i]
			if st.running {
				ct := -1.0
				if !st.crashedOnce {
					ct = cs.FirstAtS
				} else if cs.Recurring {
					c := st.upSince + cs.UptimeS
					if cs.FixAtS <= 0 || c < cs.FixAtS {
						ct = c
					}
				}
				if ct >= 0 && ct > t+1e-9 && ct < te {
					te = ct
				}
			} else if st.crashedOnce && st.restartAt > t+1e-9 && st.restartAt < te {
				te = st.restartAt
			}
		}
		for _, d := range dumps {
			alloc := dumpDemand(d) * dumpScale
			if alloc > 0 {
				if end := t + d.remaining/alloc; end < te {
					te = end
				}
			}
		}
		if rate > 0 {
			if tf := t + (m.DiskCapGB-used)*1024/rate; tf < te {
				te = tf
			}
		}

		// 推进到 te:线性积分,途中按网格采样
		for nextSample <= te && nextSample <= dur {
			ts = append(ts, nextSample)
			disk = append(disk, used+rate*(nextSample-t)/1024)
			nextSample += sampleDt
		}
		used += rate * (te - t) / 1024
		for i := range dumps {
			dumps[i].remaining -= dumpDemand(dumps[i]) * dumpScale * (te - t)
		}
		t = te

		if used >= m.DiskCapGB-1e-9 {
			dead = true
			break
		}
		// 转储完成 → 触发保留淘汰
		var alive []pDump
		for _, d := range dumps {
			if d.remaining <= 1e-6 {
				sv := &svcs[d.svcIdx]
				if !d.summary {
					sv.kept = append(sv.kept, d.sizeMB)
					if cfg.MaxKeep > 0 && len(sv.kept) > cfg.MaxKeep {
						used -= sv.kept[0] / 1024
						sv.kept = sv.kept[1:]
					}
				}
			} else {
				alive = append(alive, d)
			}
		}
		dumps = alive
		// 崩溃 / 重启
		for i, s := range m.Services {
			cs := s.Crash
			if cs == nil {
				continue
			}
			st := &svcs[i]
			if st.running {
				crash := false
				if !st.crashedOnce {
					crash = t >= cs.FirstAtS-1e-9
				} else if cs.Recurring && t-st.upSince >= cs.UptimeS-1e-9 && (cs.FixAtS <= 0 || t < cs.FixAtS) {
					crash = true
				}
				if crash {
					st.crashedOnce = true
					st.running = false
					st.crashCount++
					st.restartAt = t + pol.Delay(st.crashCount)
					plan := planDump(cfg, s, st.crashCount, m.DiskCapGB-used)
					dumps = append(dumps, pDump{svcIdx: i, remaining: plan.WriteMB, sizeMB: plan.WriteMB, capMBps: plan.CapMBps, summary: plan.Summary})
				}
			} else if st.crashedOnce && t >= st.restartAt-1e-9 {
				st.running = true
				st.upSince = t
			}
		}
	}
	for nextSample <= dur {
		ts = append(ts, nextSample)
		disk = append(disk, used)
		nextSample += sampleDt
	}
	return ts, disk
}

// MaxDeviation 两条等长曲线的最大绝对偏差
func MaxDeviation(a, b []float64) float64 {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	max := 0.0
	for i := 0; i < n; i++ {
		if d := a[i] - b[i]; d > max {
			max = d
		} else if -d > max {
			max = -d
		}
	}
	return max
}
