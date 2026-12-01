package sim

import (
	"math"
	"testing"
	"time"
)

func TestBreakerInverseTime(t *testing.T) {
	// 超得越多, 能撑的时间越短。
	k := 90.0
	cases := []struct {
		r    float64
		want float64
	}{
		{1.2, 204.55}, // 90/(1.44-1)
		{1.5, 72.0},
		{2.0, 30.0},
		{3.0, 11.25},
	}
	for _, tc := range cases {
		got := TimeToTrip(0, tc.r, k)
		if math.Abs(got-tc.want) > 0.1 {
			t.Errorf("r=%.1f ttt=%.2f, want %.2f", tc.r, got, tc.want)
		}
	}
	// 不超额定永远不跳。
	if !math.IsInf(TimeToTrip(0.5, 1.0, k), 1) {
		t.Error("r<=1 时 ttt 应为无穷")
	}
	// 热累积后存活时间缩短。
	if TimeToTrip(0.5, 2.0, k) >= TimeToTrip(0, 2.0, k) {
		t.Error("θ 越高应越快跳闸")
	}
	// ThermalTargetRatio 与 TimeToTrip 互为反解。
	r := ThermalTargetRatio(0.3, k, 10)
	ttt := TimeToTrip(0.3, r, k)
	if math.Abs(ttt-10) > 0.01 {
		t.Errorf("反解不一致 ttt=%.4f", ttt)
	}
}

func TestThermalCooling(t *testing.T) {
	// 低于额定应散热, 不会出现负 θ。
	if got := ThermalStep(0.1, 0.5, 1, 90); got >= 0.1 {
		t.Error("r<1 时 θ 应下降")
	}
	if got := ThermalStep(0, 0.5, 1, 90); got != 0 {
		t.Errorf("θ=0 散热后应保持 0, got %.4f", got)
	}
}

func TestSetCapClamp(t *testing.T) {
	v := BuildVenue(42)
	s := New(v, DefaultConfig(), 42)
	m := v.Machines[0]
	// 超过额定的值被钳位(钳位后等于当前 cap, 返回无变化)。
	s.SetCap(m.ID, 999999)
	if s.RT(m.ID).Cap > m.NominalCap+0.01 {
		t.Error("上限不能超过额定")
	}
	// 低于下限的值被钳位到开机功率。
	s.SetCap(m.ID, 1)
	if s.RT(m.ID).Cap < m.MinPower-0.01 {
		t.Error("下限不能低于开机功率")
	}
	// 合法修改生效。
	mid := (m.MinPower + m.NominalCap) / 2
	if !s.SetCap(m.ID, mid) {
		t.Error("合法修改应返回 true")
	}
}

func TestStaleReadingsUseCap(t *testing.T) {
	v := BuildVenue(7)
	s := New(v, DefaultConfig(), 7)
	// 启动后从未收到读数 → stale。
	if !s.ReadingStale(v.Machines[0].ID) {
		t.Error("冷启动应判定读数不可用")
	}
}

// TestMultiSeedRobustness 在多组种子下验证仿真器状态有界。
// 注意: 无控制器时持续满载物理上会触发热跳闸(这正是控制器存在的理由),
// 跳闸保护本身在 TestThermal* 中验证; 这里只检查 cap 与功率边界。
func TestMultiSeedRobustness(t *testing.T) {
	for _, seed := range []uint64{1, 99, 20261202, 7777777} {
		v := BuildVenue(seed)
		s := New(v, DefaultConfig(), seed)
		for i := 0; i < 600; i++ {
			s.Tick()
			for _, m := range v.Machines {
				rt := s.RT(m.ID)
				if rt.Cap < m.MinPower-0.01 || rt.Cap > m.NominalCap+0.01 {
					t.Fatalf("seed=%d %s cap 越界 %.1f", seed, m.ID, rt.Cap)
				}
				if rt.TruePowerW > m.NominalCap+50 {
					t.Fatalf("seed=%d %s 实际功率越界 %.1f", seed, m.ID, rt.TruePowerW)
				}
			}
		}
	}
}

func TestScheduleProtection(t *testing.T) {
	v := BuildVenue(1)
	s := New(v, DefaultConfig(), 1)
	m := v.Machines[0]
	m.IsComp = true
	v.Schedules = []MatchSchedule{{
		ID: "x", StoreID: m.StoreID,
		StartTime: 10 * time.Second, EndTime: 20 * time.Second,
	}}
	for i := 0; i < 25; i++ {
		s.Tick()
		now := time.Duration(i+1) * time.Second
		got := s.IsProtectedAt(m, now)
		want := now >= 10*time.Second && now < 20*time.Second
		if got != want {
			t.Errorf("t=%v protected=%v want %v", now, got, want)
		}
	}
}
