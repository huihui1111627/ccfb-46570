package control

import (
	"math"
	"testing"
	"time"

	"powermgr/sim"
)

func TestWorstCaseStaleUsesCap(t *testing.T) {
	v := sim.BuildVenue(11)
	s := sim.New(v, sim.DefaultConfig(), 11)
	ctl := New(s)
	m := v.Machines[0]
	// 冷启动无读数 → 最坏估计必须等于 cap, 不能是零。
	ctl.Tick()
	dec := ctl.Decisions()[m.CircuitID]
	for _, mwc := range dec.Machines {
		if mwc.MachineID == m.ID {
			rt := s.RT(m.ID)
			if math.Abs(mwc.EstimateW-rt.Cap) > 0.01 {
				t.Fatalf("丢失读数按 %.1f 估计, 应等于 cap %.1f", mwc.EstimateW, rt.Cap)
			}
			if !mwc.Stale {
				t.Fatal("应标记 stale")
			}
		}
	}
}

func TestStepAndRateLimits(t *testing.T) {
	v := sim.BuildVenue(23)
	cfg := sim.DefaultConfig()
	s := sim.New(v, cfg, 23)
	ctl := New(s)

	// 给一条电路施加持续满载强制窗口, 触发压功率。
	c := v.Circuits[0]
	s.AddForceWindow(sim.ForceWindow{
		MachineIDs: c.MachineIDs, Regime: sim.RegimeFull,
		Start: 0, End: 10 * time.Minute,
	})
	// 把空开调小, 制造过载。
	c.Breaker.RatingW *= 0.6

	lastCap := map[string]float64{}
	lastAt := map[string]time.Duration{}
	for _, mid := range c.MachineIDs {
		lastCap[mid] = v.Machine(mid).NominalCap
	}
	for i := 0; i < 300; i++ {
		s.Tick()
		ctl.Tick()
		now := s.Now()
		for _, mid := range c.MachineIDs {
			m := v.Machine(mid)
			rt := s.RT(mid)
			if d := math.Abs(rt.Cap - lastCap[mid]); d > m.StepLimit+0.6 {
				t.Fatalf("%s 步长超限 %.1f > %.1f", mid, d, m.StepLimit)
			}
			if math.Abs(rt.Cap-lastCap[mid]) > 0.01 {
				if at, ok := lastAt[mid]; ok && now-at < time.Second {
					t.Fatalf("%s 频率超限", mid)
				}
				lastAt[mid] = now
				lastCap[mid] = rt.Cap
			}
			if rt.Cap < m.MinPower-0.01 {
				t.Fatalf("%s 跌破开机下限", mid)
			}
		}
		if len(s.TrippedCircuits()) > 0 {
			t.Fatal("控制器介入后不应跳闸")
		}
	}
}

func TestAlertAndSuggestions(t *testing.T) {
	v := sim.BuildVenue(23)
	s := sim.New(v, sim.DefaultConfig(), 23)
	ctl := New(s)
	c := v.Circuits[0]
	// 极端欠容量: 全部压到下限也不够, 必须告警。
	var floor float64
	for _, mid := range c.MachineIDs {
		floor += v.Machine(mid).MinPower
	}
	c.Breaker.RatingW = floor * 0.5
	s.AddForceWindow(sim.ForceWindow{
		MachineIDs: c.MachineIDs, Regime: sim.RegimeFull,
		Start: 0, End: 10 * time.Minute,
	})
	for i := 0; i < 120; i++ {
		s.Tick()
		ctl.Tick()
	}
	if len(ctl.Alerts()) == 0 {
		t.Fatal("应产生告警")
	}
	al := ctl.Alerts()[0]
	if len(al.Suggestions) == 0 {
		t.Fatal("应给出关机建议")
	}
	// 建议必须按影响从小到大。
	for i := 1; i < len(al.Suggestions); i++ {
		if al.Suggestions[i].Impact < al.Suggestions[i-1].Impact {
			t.Fatal("关机建议未按影响排序")
		}
	}
}

func TestReleaseAfterLoadDrops(t *testing.T) {
	v := sim.BuildVenue(23)
	s := sim.New(v, sim.DefaultConfig(), 23)
	ctl := New(s)
	c := v.Circuits[0]
	c.Breaker.RatingW *= 0.7
	// 第一轮满载触发压功率。
	s.AddForceWindow(sim.ForceWindow{
		MachineIDs: c.MachineIDs, Regime: sim.RegimeFull,
		Start: 0, End: 2 * time.Minute,
	})
	for i := 0; i < 120; i++ {
		s.Tick()
		ctl.Tick()
	}
	throttled := 0
	for _, mid := range c.MachineIDs {
		if s.RT(mid).Cap < v.Machine(mid).NominalCap-0.5 {
			throttled++
		}
	}
	if throttled == 0 {
		t.Fatal("过载阶段应有机器被压")
	}

	// 第二轮: 先空载冷却 3 分钟, 再重新满载。要求 cap 能随需求放开,
	// 且第二轮满载在控制器作用下依然不跳闸。
	s.AddForceWindow(sim.ForceWindow{
		MachineIDs: c.MachineIDs, Regime: sim.RegimeIdle,
		Start: 2 * time.Minute, End: 5 * time.Minute,
	})
	s.AddForceWindow(sim.ForceWindow{
		MachineIDs: c.MachineIDs, Regime: sim.RegimeFull,
		Start: 5 * time.Minute, End: 10 * time.Minute,
	})
	for i := 0; i < 600-120; i++ {
		s.Tick()
		ctl.Tick()
	}
	if len(s.TrippedCircuits()) > 0 {
		t.Fatalf("第二轮满载跳闸: %v", s.TrippedCircuits())
	}
	// 第二轮满载时被压机器的实际功率必须能随需求恢复到 cap(没被锁死在下限)。
	stuckAtFloor := 0
	for _, mid := range c.MachineIDs {
		m := v.Machine(mid)
		rt := s.RT(mid)
		if rt.Cap <= m.MinPower+0.5 && rt.DemandW > m.MinPower*1.5 {
			stuckAtFloor++
		}
	}
	if stuckAtFloor > len(c.MachineIDs)/3 {
		t.Fatalf("%d 台机器有高需求却被锁死在开机下限", stuckAtFloor)
	}
}
