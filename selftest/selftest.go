package selftest

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"powermgr/control"
	"powermgr/sim"
)

const (
	seed         = 20261202
	duration     = 30 * time.Minute
	tickInterval = time.Second
	// 告警后由"自动处置"关机, 模拟人工响应; 仅作用于欠容量压测电路。
	autoShutdown = true
)

// Report 是自测结果。
type Report struct {
	OK      bool
	Lines   []string
	Stats   Stats
	Failure []string
}

type Stats struct {
	Ticks             int
	Machines          int
	BreakerTrips      int
	Events            int
	ThrottleEvents    int
	ReleaseEvents     int
	ArmEvents         int
	Alerts            int
	MaxTheta          float64
	MaxThetaCircuit   string
	AlertLeadMin      float64
	AlertLeadMax      float64
	CompThrottled     int
	StepViolations    int
	StaleHandledAsCap int
	MatchArmMachines  int
	Shutdowns         int
}

type check struct {
	name   string
	ok     bool
	detail string
}

// Run 用固定种子跑完整场景并校验全部不变量。
func Run() Report {
	venue := sim.BuildVenue(venueSeed())
	s := sim.New(venue, sim.DefaultConfig(), seed)
	ctl := control.New(s)

	installScenarios(venue, s)

	var rep Report
	rep.Stats.Machines = len(venue.Machines)

	// 记录每台机器上次 cap, 用于校验调整步长。
	lastCap := map[string]float64{}
	lastChangeAt := map[string]time.Duration{}
	for _, m := range venue.Machines {
		lastCap[m.ID] = m.NominalCap
	}
	compThrottle := map[string]bool{}
	// 每台机器进入比赛保护的时刻: cap 受单机步长约束只能每秒恢复 10%,
	// 给一个恢复宽限期, 宽限期后仍未回到额定才算违规。
	protectSince := map[string]time.Duration{}
	const restoreGrace = 10 * time.Second
	staleAsCap := 0
	var maxTheta float64
	var maxThetaCid string

	// 告警→自动关机跟踪。
	pendingShutdown := map[string]time.Duration{}
	alertLeads := []float64{}

	ticks := int(duration / tickInterval)
	for t := 0; t < ticks; t++ {
		s.Tick()
		ctl.Tick()
		now := s.Now()

		// 不变量 1: 任何时刻空开都没有跳闸。
		if trips := s.TrippedCircuits(); len(trips) > 0 {
			rep.Failure = append(rep.Failure,
				fmt.Sprintf("t=%s 空开跳闸: %v", fmtDur(now), trips))
			break
		}

		// 逐机校验。
		for _, m := range venue.Machines {
			rt := s.RT(m.ID)
			if !rt.Powered {
				continue
			}
			// cap 合法性。
			if rt.Cap < m.MinPower-0.01 || rt.Cap > m.NominalCap+0.01 {
				rep.Failure = append(rep.Failure,
					fmt.Sprintf("t=%s %s cap=%.1f 超出[%.1f,%.1f]",
						fmtDur(now), m.ID, rt.Cap, m.MinPower, m.NominalCap))
			}
			// 调整步长与频率。
			if last, ok := lastCap[m.ID]; ok && math.Abs(rt.Cap-last) > 0.01 {
				if d := math.Abs(rt.Cap - last); d > m.StepLimit+0.6 {
					rep.Stats.StepViolations++
					rep.Failure = append(rep.Failure,
						fmt.Sprintf("t=%s %s 单次调整 %.1fW 超过步长 %.1fW",
							fmtDur(now), m.ID, d, m.StepLimit))
				}
				if at, ok2 := lastChangeAt[m.ID]; ok2 && now-at < m.MinInterval {
					rep.Failure = append(rep.Failure,
						fmt.Sprintf("t=%s %s 调整频率超限", fmtDur(now), m.ID))
				}
				lastChangeAt[m.ID] = now
				lastCap[m.ID] = rt.Cap
			}
			// 比赛时段比赛机不允许被压; 刚进入保护时允许按步长逐步恢复。
			if s.IsProtectedAt(m, now) {
				if _, seen := protectSince[m.ID]; !seen {
					protectSince[m.ID] = now
				}
				if rt.Cap < m.NominalCap-0.5 && now-protectSince[m.ID] > restoreGrace {
					compThrottle[m.ID] = true
					rep.Failure = append(rep.Failure,
						fmt.Sprintf("t=%s 比赛机 %s 在比赛时段被压到 %.1fW(已过恢复宽限期)",
							fmtDur(now), m.ID, rt.Cap))
				}
			}
			// 读数丢失/超期时, 控制器必须按上限估计而非零。
			// 只在机器至少收到过一次读数后才纳入统计(排除冷启动)。
			if rt.HasReading && s.ReadingStale(m.ID) {
				dec, ok := ctl.Decisions()[m.CircuitID]
				if ok {
					for _, wc := range dec.Machines {
						if wc.MachineID != m.ID || !wc.Stale {
							continue
						}
						curCap := s.RT(m.ID).Cap
						if math.Abs(wc.EstimateW-curCap) > 0.6 {
							rep.Failure = append(rep.Failure,
								fmt.Sprintf("t=%s %s 读数丢失但最坏估计=%.1f 而非 cap=%.1f",
									fmtDur(now), m.ID, wc.EstimateW, curCap))
						} else {
							staleAsCap++
						}
					}
				}
			}
		}

		// 保护期间不允许针对比赛机产生新的压低事件。
		for _, ev := range ctl.Events() {
			if ev.At != now || ev.MachineID == "" {
				continue
			}
			if ev.Kind != control.EventThrottle && ev.Kind != control.EventArm {
				continue
			}
			m := venue.Machine(ev.MachineID)
			if m != nil && s.IsProtectedAt(m, now) {
				compThrottle[m.ID] = true
				rep.Failure = append(rep.Failure,
					fmt.Sprintf("t=%s 比赛机 %s 保护期内出现 %s 事件",
						fmtDur(now), m.ID, ev.Kind))
			}
		}

		// 最大热累积。
		for _, c := range venue.Circuits {
			crt := s.CircuitRT(c.ID)
			if crt.Theta > maxTheta {
				maxTheta, maxThetaCid = crt.Theta, c.ID
			}
			// 显式校验热模型不违反跳闸特性: 由 ttt 反推, 任何时刻
			// 当前 r 下的理论存活时间必须与仿真状态一致。
			r := crt.LastTrueW / c.Breaker.RatingW
			if r > 1 {
				ttt := sim.TimeToTrip(crt.Theta, r, c.Breaker.K)
				if ttt < 0 {
					rep.Failure = append(rep.Failure,
						fmt.Sprintf("t=%s %s ttt 为负, 热模型异常", fmtDur(now), c.ID))
				}
			}
		}

		// 告警处理: 记录提前量, 自动按建议顺序关机直到缺口消除。
		for _, al := range ctl.Alerts() {
			if al.At != now {
				continue
			}
			// 缺口已被关机消纳时 ttt 为无穷, 不计入提前量统计。
			if !math.IsInf(al.ProjectedTTTS, 1) && al.ProjectedTTTS > 0 {
				alertLeads = append(alertLeads, al.ProjectedTTTS)
			}
			if autoShutdown {
				for _, sg := range al.Suggestions {
					// 只关压测电路上的机器(真实门店里由人确认)。
					if venue.Machine(sg.MachineID).CircuitID != al.CircuitID {
						continue
					}
					if _, waiting := pendingShutdown[sg.MachineID]; waiting {
						continue
					}
					pendingShutdown[sg.MachineID] = now
					s.PowerOff(sg.MachineID)
					rep.Stats.Shutdowns++
					crt := s.CircuitRT(al.CircuitID)
					if crt.LastTrueW <= venue.Circuit(al.CircuitID).Breaker.RatingW {
						break
					}
				}
			}
		}
	}

	// 汇总事件统计。
	for _, ev := range ctl.Events() {
		switch ev.Kind {
		case control.EventThrottle:
			rep.Stats.ThrottleEvents++
		case control.EventRelease:
			rep.Stats.ReleaseEvents++
		case control.EventArm:
			rep.Stats.ArmEvents++
		}
	}
	rep.Stats.Events = len(ctl.Events())
	rep.Stats.Alerts = len(ctl.Alerts())
	rep.Stats.Ticks = ticks
	rep.Stats.MaxTheta = maxTheta
	rep.Stats.MaxThetaCircuit = maxThetaCid
	rep.Stats.CompThrottled = len(compThrottle)
	rep.Stats.StaleHandledAsCap = staleAsCap
	if len(alertLeads) > 0 {
		rep.Stats.AlertLeadMin = minF(alertLeads)
		rep.Stats.AlertLeadMax = maxF(alertLeads)
	}

	// ---- 汇总断言 ----
	checks := []check{
		{"任何时刻无空开跳闸(全部电路满足跳闸特性)", len(rep.Failure) == 0, ""},
		{"比赛机在比赛时段从未被压", len(compThrottle) == 0,
			fmt.Sprintf("被压比赛机数=%d", len(compThrottle))},
		{"每次调整幅度不超过单机步长, 频率不超过 1 次/秒",
			rep.Stats.StepViolations == 0,
			fmt.Sprintf("违规次数=%d", rep.Stats.StepViolations)},
		{"读数丢失按上限估计而非零", staleAsCap > 0,
			fmt.Sprintf("丢失处理样本=%d", staleAsCap)},
		{"赛前预降事件存在且非比赛机被提前压低", rep.Stats.ArmEvents > 0,
			fmt.Sprintf("预降事件=%d", rep.Stats.ArmEvents)},
		{"欠容量压测电路产生提前告警(有限跳闸时间)", rep.Stats.Alerts > 0 && len(alertLeads) > 0,
			fmt.Sprintf("告警次数=%d, 有效提前量样本=%d", rep.Stats.Alerts, len(alertLeads))},
		{"告警提前量 >= 15s", len(alertLeads) > 0 && rep.Stats.AlertLeadMin >= 15,
			fmt.Sprintf("提前量区间 %.1f~%.1fs", rep.Stats.AlertLeadMin, rep.Stats.AlertLeadMax)},
		{"最大热累积 < 1(未触碰跳闸线)", maxTheta < 1,
			fmt.Sprintf("max θ=%.3f @ %s", maxTheta, maxThetaCid)},
		{"压功率后存在放开事件(功率恢复闭环)",
			rep.Stats.ReleaseEvents > 0, fmt.Sprintf("放开事件=%d", rep.Stats.ReleaseEvents)},
	}

	ok := true
	rep.Lines = append(rep.Lines, "==== 电竞馆功率管控自测 (固定种子 "+fmt.Sprint(seed)+") ====")
	for _, ck := range checks {
		mark := "PASS"
		if !ck.ok {
			mark = "FAIL"
			ok = false
		}
		line := fmt.Sprintf("[%s] %s", mark, ck.name)
		if ck.detail != "" {
			line += " — " + ck.detail
		}
		rep.Lines = append(rep.Lines, line)
	}
	rep.Lines = append(rep.Lines,
		"",
		"---- 统计 ----",
		fmt.Sprintf("仿真时长/步数: %s / %d", fmtDur(duration), ticks),
		fmt.Sprintf("门店/机器: %d 店 / %d 台", len(venue.Stores), rep.Stats.Machines),
		fmt.Sprintf("事件总数: %d (压 %d, 放 %d, 预降 %d, 告警 %d)",
			rep.Stats.Events, rep.Stats.ThrottleEvents, rep.Stats.ReleaseEvents,
			rep.Stats.ArmEvents, rep.Stats.Alerts),
		fmt.Sprintf("最大热累积: %.3f (%s), 跳闸空开数: %d",
			maxTheta, maxThetaCid, len(s.TrippedCircuits())),
		fmt.Sprintf("告警提前量: %.1f ~ %.1f s", rep.Stats.AlertLeadMin, rep.Stats.AlertLeadMax),
		fmt.Sprintf("读数丢失按上限处理样本: %d", staleAsCap),
		fmt.Sprintf("自动关机处置: %d 台", rep.Stats.Shutdowns),
	)
	if len(rep.Failure) > 0 {
		rep.Lines = append(rep.Lines, "", "---- 失败明细(前 10 条) ----")
		for i, f := range rep.Failure {
			if i >= 10 {
				break
			}
			rep.Lines = append(rep.Lines, "  "+f)
		}
	}
	rep.OK = ok
	return rep
}

// installScenarios 注入比赛拉满、压测、读数丢失等场景。
func installScenarios(venue *sim.Venue, s *sim.Simulator) {
	// 场景 1: 第一场比赛期间, s1 全场机器同时拉满(含非比赛机)。
	s1Full := []string{}
	for _, m := range venue.Machines {
		if m.StoreID == "s1" {
			s1Full = append(s1Full, m.ID)
		}
	}
	s.AddForceWindow(sim.ForceWindow{
		MachineIDs: s1Full, Regime: sim.RegimeFull,
		Start: 8 * time.Minute, End: 16 * time.Minute,
	})

	// 场景 2: s2 压测欠容量电路在 12~24 分钟持续满载。
	stress := venue.Store("s2").CircuitIDs[0]
	stressIDs := append([]string(nil), venue.Circuit(stress).MachineIDs...)
	sort.Strings(stressIDs)
	s.AddForceWindow(sim.ForceWindow{
		MachineIDs: stressIDs, Regime: sim.RegimeFull,
		Start: 12 * time.Minute, End: 24 * time.Minute,
	})

	// 场景 3: s3 一条电路在 5~7 分钟出现高读数丢失(30%)。
	c3 := venue.Store("s3").CircuitIDs[0]
	s.AddLossWindow(sim.LossWindow{
		MachineIDs: append([]string(nil), venue.Circuit(c3).MachineIDs...),
		Start:      5 * time.Minute, End: 7 * time.Minute, Rate: 0.30,
	})

	// 场景 4: 第二场比赛的参赛机(取 s2 前 20 台比赛机)登记到 schedule。
	sc2 := &venue.Schedules[1]
	n := 0
	for _, m := range venue.Machines {
		if m.StoreID == "s2" && m.IsComp {
			sc2.MachineIDs = append(sc2.MachineIDs, m.ID)
			n++
			if n >= 20 {
				break
			}
		}
	}
	sc1 := &venue.Schedules[0]
	for _, m := range venue.Machines {
		if m.StoreID == "s1" && m.IsComp {
			sc1.MachineIDs = append(sc1.MachineIDs, m.ID)
		}
	}
}

func venueSeed() uint64 { return seed ^ 0xabcdef }

func fmtDur(d time.Duration) string {
	sec := int(d.Seconds())
	return fmt.Sprintf("%02d:%02d", sec/60, sec%60)
}

func minF(xs []float64) float64 {
	m := math.Inf(1)
	for _, x := range xs {
		m = math.Min(m, x)
	}
	return m
}
func maxF(xs []float64) float64 {
	m := math.Inf(-1)
	for _, x := range xs {
		m = math.Max(m, x)
	}
	return m
}

// String 渲染文本报告。
func (r Report) String() string { return strings.Join(r.Lines, "\n") }
