package main

import (
	"embed"
	"encoding/json"
	"io/fs"
	"log"
	"net/http"
	"time"

	"powermgr/control"
	"powermgr/sim"
)

//go:embed web/static
var staticFS embed.FS

const serveSeed = 20261202

type server struct {
	venue *sim.Venue
	sim   *sim.Simulator
	ctl   *control.Controller
	start time.Time
}

func runServer(addr string) {
	venue := sim.BuildVenue(serveSeed ^ 0xabcdef)
	s := sim.New(venue, sim.DefaultConfig(), serveSeed)
	installServeScenarios(venue, s)
	ctl := control.New(s)
	srv := &server{venue: venue, sim: s, ctl: ctl, start: time.Now()}

	go srv.loop()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/state", srv.handleState)
	mux.HandleFunc("GET /api/events", srv.handleEvents)
	mux.HandleFunc("GET /api/alerts", srv.handleAlerts)
	mux.HandleFunc("GET /api/schedules", srv.handleSchedules)
	mux.HandleFunc("GET /api/incident", srv.handleIncident)

	sub, err := fs.Sub(staticFS, "web/static")
	if err != nil {
		log.Fatal(err)
	}
	mux.Handle("GET /", http.FileServerFS(sub))

	log.Printf("电竞馆功率管控服务启动: http://localhost%s", addr)
	log.Fatal(http.ListenAndServe(addr, mux))
}

func (srv *server) loop() {
	ticker := time.NewTicker(time.Second)
	for range ticker.C {
		srv.sim.Tick()
		srv.ctl.Tick()
	}
}

// installServeScenarios 与自测同一批场景, 按墙钟平移到启动后几分钟,
// 方便打开网页就能看到预降→比赛拉满→控制的完整过程。
func installServeScenarios(venue *sim.Venue, s *sim.Simulator) {
	// 把比赛时间平移到启动后 3 分钟 / 10 分钟, 预降窗口随之提前。
	for i := range venue.Schedules {
		sc := &venue.Schedules[i]
		sc.StartTime += 3 * time.Minute
		sc.EndTime += 3 * time.Minute
	}
	sc1 := &venue.Schedules[0]
	sc2 := &venue.Schedules[1]
	for _, m := range venue.Machines {
		if m.StoreID == "s1" && m.IsComp {
			sc1.MachineIDs = append(sc1.MachineIDs, m.ID)
		}
		if m.StoreID == "s2" && m.IsComp && len(sc2.MachineIDs) < 20 {
			sc2.MachineIDs = append(sc2.MachineIDs, m.ID)
		}
	}

	s1Full := []string{}
	stressIDs := []string{}
	stress := venue.Store("s2").CircuitIDs[0]
	for _, m := range venue.Machines {
		if m.StoreID == "s1" {
			s1Full = append(s1Full, m.ID)
		}
		if m.CircuitID == stress {
			stressIDs = append(stressIDs, m.ID)
		}
	}
	s.AddForceWindow(sim.ForceWindow{
		MachineIDs: s1Full, Regime: sim.RegimeFull,
		Start: sc1.StartTime, End: sc1.EndTime,
	})
	s.AddForceWindow(sim.ForceWindow{
		MachineIDs: stressIDs, Regime: sim.RegimeFull,
		Start: 12 * time.Minute, End: 24 * time.Minute,
	})
	c3 := venue.Store("s3").CircuitIDs[0]
	s.AddLossWindow(sim.LossWindow{
		MachineIDs: append([]string(nil), venue.Circuit(c3).MachineIDs...),
		Start:      5 * time.Minute, End: 7 * time.Minute, Rate: 0.30,
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	enc := json.NewEncoder(w)
	if err := enc.Encode(v); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}
