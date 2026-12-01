package main

import (
	"math"
	"net/http"
	"strconv"
	"time"

	"powermgr/control"
)

// machineDTO 是网页用的单机视图。
type machineDTO struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	RowID       string  `json:"rowId"`
	CircuitID   string  `json:"circuitId"`
	IsComp      bool    `json:"isComp"`
	Powered     bool    `json:"powered"`
	TrueW       float64 `json:"trueW"`
	DemandW     float64 `json:"demandW"`
	CapW        float64 `json:"capW"`
	NominalCapW float64 `json:"nominalCapW"`
	MinPowerW   float64 `json:"minPowerW"`
	Throttled   bool    `json:"throttled"`
	ReductionW  float64 `json:"reductionW"`
	Stale       bool    `json:"stale"`
	Protected   bool    `json:"protected"`
	WorstCaseW  float64 `json:"worstCaseW"`
	Impact      float64 `json:"impact"`
	ReadingAgeS float64 `json:"readingAgeS"`
}

type breakerDTO struct {
	RatingW       float64  `json:"ratingW"`
	InstantRatio  float64  `json:"instantRatio"`
	K             float64  `json:"k"`
	Theta         float64  `json:"theta"`
	Tripped       bool     `json:"tripped"`
	ProjectedTTTS *float64 `json:"projectedTttS"` // null = 不会热跳闸(∞)
}

type circuitDTO struct {
	ID         string         `json:"id"`
	Name       string         `json:"name"`
	StoreID    string         `json:"storeId"`
	Breaker    breakerDTO     `json:"breaker"`
	TrueW      float64        `json:"trueW"`
	WorstCaseW float64        `json:"worstCaseW"`
	MarginW    float64        `json:"marginW"`
	MarginPct  float64        `json:"marginPct"`
	Armed      bool           `json:"armed"`
	Alert      *control.Alert `json:"alert,omitempty"`
	MachineIDs []string       `json:"machineIds"`
}

type rowDTO struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	MachineIDs []string `json:"machineIds"`
}

type storeDTO struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	CircuitIDs []string `json:"circuitIds"`
	RowIDs     []string `json:"rowIds"`
}

type scheduleDTO struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	StoreID    string   `json:"storeId"`
	StartS     float64  `json:"startS"`
	EndS       float64  `json:"endS"`
	ArmLeadS   float64  `json:"armLeadS"`
	MachineIDs []string `json:"machineIds"`
	Active     bool     `json:"active"`
	Arming     bool     `json:"arming"`
}

type stateDTO struct {
	ElapsedS  float64       `json:"elapsedS"`
	Stores    []storeDTO    `json:"stores"`
	Rows      []rowDTO      `json:"rows"`
	Circuits  []circuitDTO  `json:"circuits"`
	Machines  []machineDTO  `json:"machines"`
	Schedules []scheduleDTO `json:"schedules"`
}

func (srv *server) handleState(w http.ResponseWriter, r *http.Request) {
	now := srv.sim.Now()
	venue := srv.sim.Venue()
	decisions := srv.ctl.Decisions()

	dto := stateDTO{ElapsedS: now.Seconds()}

	for _, st := range venue.Stores {
		dto.Stores = append(dto.Stores, storeDTO{
			ID: st.ID, Name: st.Name,
			CircuitIDs: st.CircuitIDs, RowIDs: st.RowIDs,
		})
	}
	for _, row := range venue.Rows {
		dto.Rows = append(dto.Rows, rowDTO{
			ID: row.ID, Name: row.Name, MachineIDs: row.MachineIDs,
		})
	}

	wcByMachine := map[string]control.MachineWC{}
	for _, c := range venue.Circuits {
		dec := decisions[c.ID]
		crt := srv.sim.CircuitRT(c.ID)
		c := c
		var ttt *float64
		if !math.IsInf(dec.ProjectedTTTS, 1) {
			v := dec.ProjectedTTTS
			ttt = &v
		}
		cdto := circuitDTO{
			ID:         c.ID,
			Name:       c.Name,
			StoreID:    c.StoreID,
			TrueW:      crt.LastTrueW,
			MachineIDs: c.MachineIDs,
			Breaker: breakerDTO{
				RatingW:       c.Breaker.RatingW,
				InstantRatio:  c.Breaker.InstantRatio,
				K:             c.Breaker.K,
				Theta:         crt.Theta,
				Tripped:       crt.Tripped,
				ProjectedTTTS: ttt,
			},
			WorstCaseW: dec.WorstCaseW,
			MarginW:    dec.MarginW,
			MarginPct:  dec.MarginPct,
			Armed:      dec.Armed,
			Alert:      dec.Alert,
		}
		dto.Circuits = append(dto.Circuits, cdto)
		for _, mwc := range dec.Machines {
			wcByMachine[mwc.MachineID] = mwc
		}
	}

	for _, m := range venue.Machines {
		rt := srv.sim.RT(m.ID)
		stale := srv.sim.ReadingStale(m.ID)
		age := 0.0
		if rt.HasReading {
			age = (now - rt.LastReadingAt).Seconds()
		}
		mdto := machineDTO{
			ID:          m.ID,
			Name:        m.Name,
			RowID:       m.RowID,
			CircuitID:   m.CircuitID,
			IsComp:      m.IsComp,
			Powered:     rt.Powered,
			TrueW:       rt.TruePowerW,
			DemandW:     rt.DemandW,
			CapW:        rt.Cap,
			NominalCapW: m.NominalCap,
			MinPowerW:   m.MinPower,
			Throttled:   rt.Throttled(m),
			ReductionW:  rt.ReductionW(m),
			Stale:       stale,
			Protected:   srv.sim.IsProtectedAt(m, now),
			Impact:      m.Impact,
			ReadingAgeS: age,
		}
		if mwc, ok := wcByMachine[m.ID]; ok {
			mdto.WorstCaseW = mwc.EstimateW
		}
		dto.Machines = append(dto.Machines, mdto)
	}

	for _, sc := range venue.Schedules {
		dto.Schedules = append(dto.Schedules, scheduleDTO{
			ID: sc.ID, Name: sc.Name, StoreID: sc.StoreID,
			StartS: sc.StartTime.Seconds(), EndS: sc.EndTime.Seconds(),
			ArmLeadS: sc.ArmLead.Seconds(), MachineIDs: sc.MachineIDs,
			Active: now >= sc.StartTime && now < sc.EndTime,
			Arming: now >= sc.StartTime-sc.ArmLead && now < sc.StartTime,
		})
	}
	writeJSON(w, dto)
}

func (srv *server) handleEvents(w http.ResponseWriter, r *http.Request) {
	from := 0.0
	if v := r.URL.Query().Get("fromS"); v != "" {
		from, _ = strconv.ParseFloat(v, 64)
	}
	to := 1e18
	if v := r.URL.Query().Get("toS"); v != "" {
		to, _ = strconv.ParseFloat(v, 64)
	}
	cid := r.URL.Query().Get("circuitId")
	out := []control.Event{}
	for _, ev := range srv.ctl.Events() {
		sec := ev.At.Seconds()
		if sec < from || sec > to {
			continue
		}
		if cid != "" && ev.CircuitID != cid {
			continue
		}
		out = append(out, ev)
	}
	writeJSON(w, out)
}

func (srv *server) handleAlerts(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, srv.ctl.Alerts())
}

func (srv *server) handleSchedules(w http.ResponseWriter, r *http.Request) {
	type sc struct {
		scheduleDTO
	}
	now := srv.sim.Now()
	out := []scheduleDTO{}
	for _, s := range srv.venue.Schedules {
		out = append(out, scheduleDTO{
			ID: s.ID, Name: s.Name, StoreID: s.StoreID,
			StartS: s.StartTime.Seconds(), EndS: s.EndTime.Seconds(),
			ArmLeadS: s.ArmLead.Seconds(), MachineIDs: s.MachineIDs,
			Active: now >= s.StartTime && now < s.EndTime,
			Arming: now >= s.StartTime-s.ArmLead && now < s.StartTime,
		})
	}
	writeJSON(w, out)
}

// handleIncident 回放一次接近跳闸的过程: 给定时间窗, 返回该窗口前后
// 某条电路的事件流与逐秒决策轨迹。
func (srv *server) handleIncident(w http.ResponseWriter, r *http.Request) {
	cid := r.URL.Query().Get("circuitId")
	centerS, _ := strconv.ParseFloat(r.URL.Query().Get("centerS"), 64)
	windowS, _ := strconv.ParseFloat(r.URL.Query().Get("windowS"), 64)
	if windowS <= 0 {
		windowS = 60
	}
	from := time.Duration((centerS - windowS) * float64(time.Second))
	to := time.Duration((centerS + windowS) * float64(time.Second))

	events := []control.Event{}
	for _, ev := range srv.ctl.Events() {
		if ev.At < from || ev.At > to {
			continue
		}
		if cid != "" && ev.CircuitID != cid {
			continue
		}
		events = append(events, ev)
	}
	writeJSON(w, map[string]any{
		"circuitId": cid,
		"fromS":     from.Seconds(),
		"toS":       to.Seconds(),
		"events":    events,
	})
}
