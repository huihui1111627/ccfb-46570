package sim

import (
	"math/rand/v2"
	"time"
)

// Venue 保存整店拓扑。
type Venue struct {
	Stores    []*Store
	Rows      []*Row
	Circuits  []*Circuit
	Machines  []*Machine
	Schedules []MatchSchedule

	machineByID map[string]*Machine
	circuitByID map[string]*Circuit
	rowByID     map[string]*Row
}

func (v *Venue) Machine(id string) *Machine { return v.machineByID[id] }
func (v *Venue) Circuit(id string) *Circuit { return v.circuitByID[id] }
func (v *Venue) Row(id string) *Row         { return v.rowByID[id] }
func (v *Venue) Store(id string) *Store {
	for _, s := range v.Stores {
		if s.ID == id {
			return s
		}
	}
	return nil
}

// BuildVenue 用固定种子构建 3 家店共 306 台机器的确定性拓扑。
//
// 普通电路空开按 1.05 倍机器额定总和配置(满载略有余量, 但叠加读数滞后
// 与热累积, 工况快速爬升时需要控制器介入); 最后一家店含一条故意欠容量
// 的压测电路, 用于覆盖"压到下限仍不够→告警→建议关机"分支。
func BuildVenue(seed uint64) *Venue {
	rng := rand.New(rand.NewPCG(seed, seed*7+13))
	v := &Venue{
		machineByID: map[string]*Machine{},
		circuitByID: map[string]*Circuit{},
		rowByID:     map[string]*Row{},
	}

	type storeSpec struct {
		id, name  string
		rows, per int // 排数, 每排机器数
		ratingMul float64
		stress    bool // 是否含欠容量压测电路
	}
	specs := []storeSpec{
		{"s1", "南京西路旗舰店", 5, 30, 1.05, false}, // 150 台
		{"s2", "陆家嘴中心店", 6, 18, 1.05, true},   // 108 台(含压测电路)
		{"s3", "五角场店", 4, 12, 1.05, false},    // 48 台
	}

	for _, sp := range specs {
		store := &Store{ID: sp.id, Name: sp.name}
		v.Stores = append(v.Stores, store)

		for r := 0; r < sp.rows; r++ {
			rowID := sp.id + "-r" + itoa(r+1)
			row := &Row{ID: rowID, Name: sp.name + " 第" + itoa(r+1) + "排", StoreID: sp.id}
			v.Rows = append(v.Rows, row)
			store.RowIDs = append(store.RowIDs, rowID)
			v.rowByID[rowID] = row

			// 每排两条电路, 各带一半机器。
			circuits := [2]*Circuit{
				newCircuit(rowID+"-A", sp.name+" 第"+itoa(r+1)+"排 A 路", sp.id),
				newCircuit(rowID+"-B", sp.name+" 第"+itoa(r+1)+"排 B 路", sp.id),
			}
			for k := range circuits {
				v.Circuits = append(v.Circuits, circuits[k])
				v.circuitByID[circuits[k].ID] = circuits[k]
				store.CircuitIDs = append(store.CircuitIDs, circuits[k].ID)
			}

			for i := 0; i < sp.per; i++ {
				idx := r*sp.per + i + 1
				mID := rowID + "-m" + itoa(i+1)
				// 高配机参数带固定种子抖动, 600~900W。
				nominal := 600.0 + rng.Float64()*300.0
				m := &Machine{
					ID:          mID,
					Name:        sp.name + "-" + itoa(idx) + "号机",
					StoreID:     sp.id,
					RowID:       rowID,
					CircuitID:   circuits[i%2].ID,
					MinPower:    round1(180 + rng.Float64()*40),
					NominalCap:  round1(nominal),
					StepLimit:   round1(nominal * 0.10), // 单次最多调额定的 10%
					MinInterval: time.Second,
					IsComp:      false,
					Impact:      round2(0.5 + rng.Float64()),
				}
				v.Machines = append(v.Machines, m)
				v.machineByID[mID] = m
				row.MachineIDs = append(row.MachineIDs, mID)
				c := circuits[i%2]
				c.MachineIDs = append(c.MachineIDs, mID)
			}
		}

		// 给每条电路配空开。
		for _, cid := range store.CircuitIDs {
			c := v.circuitByID[cid]
			var sum float64
			for _, mid := range c.MachineIDs {
				sum += v.machineByID[mid].NominalCap
			}
			c.Breaker = BreakerSpec{
				ID:           "brk-" + c.ID,
				RatingW:      round1(sum * sp.ratingMul),
				InstantRatio: 5.0,
				K:            90.0,
			}
		}

		// 压测电路: 取该店第一条电路, 换成欠容量空开(额定只够下限总和
		// 的 1.6 倍): 平时中等负载安全, 持续满载时机器全部压到开机下限
		// 仍有结构性缺口, 控制器须提前告警; 冷态 r≈1.56, 跳闸时间约 25s,
		// 给人工/自动关机留出 >15s 的可量化提前量。
		if sp.stress {
			c := v.circuitByID[store.CircuitIDs[0]]
			var floorSum float64
			for _, mid := range c.MachineIDs {
				floorSum += v.machineByID[mid].MinPower
			}
			c.Breaker.RatingW = round1(floorSum * 1.6)
			c.Name += "(压测欠容量)"
		}

		// 标记一批比赛机(每店前两排的前 10 台)。
		n := 0
		for _, rid := range store.RowIDs {
			row := v.rowByID[rid]
			for _, mid := range row.MachineIDs {
				if n >= 20 {
					break
				}
				v.machineByID[mid].IsComp = true
				n++
			}
			if n >= 20 {
				break
			}
		}
	}

	v.Schedules = defaultSchedules()
	return v
}

func newCircuit(id, name, storeID string) *Circuit {
	return &Circuit{ID: id, Name: name, StoreID: storeID}
}

// defaultSchedules 登记两场比赛(相对仿真起点的时间)。
func defaultSchedules() []MatchSchedule {
	return []MatchSchedule{
		{
			ID:        "match-1",
			Name:      "城市赛决赛(南京西路店全场)",
			StoreID:   "s1",
			StartTime: 8 * time.Minute,
			EndTime:   16 * time.Minute,
			ArmLead:   5 * time.Minute,
		},
		{
			ID:        "match-2",
			Name:      "周常训练赛(陆家嘴中心店部分机位)",
			StoreID:   "s2",
			StartTime: 18 * time.Minute,
			EndTime:   25 * time.Minute,
			ArmLead:   5 * time.Minute,
		},
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

func round1(x float64) float64 { return float64(int(x*10+0.5)) / 10 }
func round2(x float64) float64 { return float64(int(x*100+0.5)) / 100 }
