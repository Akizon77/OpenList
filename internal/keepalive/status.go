package keepalive

import "time"

type Status struct {
	Status    string    `json:"status"`
	Last      time.Time `json:"last"`
	Deadline  time.Time `json:"deadline"`
	Next      time.Time `json:"next"`
	LastCheck time.Time `json:"last_check"`
	Reason    string    `json:"reason"`
	Failures  int       `json:"failures"`
	Warning   string    `json:"warning"`
	Film      string    `json:"film"`
	Position  int64     `json:"position"`
	Duration  int64     `json:"duration"`
	Bytes     int64     `json:"bytes"`
	Running   bool      `json:"running"`
}

func (s *Service) Status(id uint) Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.mounts[id]
	if m == nil {
		return Status{Status: "disabled"}
	}
	st := m.state
	r := Status{Status: st.Status, Last: st.Last, Next: st.Next, LastCheck: st.LastCheck, Reason: st.Reason, Failures: st.Failures, Warning: st.Warning, Film: st.Video.Name, Position: st.Position, Duration: st.Video.Ticks, Bytes: st.Bytes, Running: m.running != nil}
	if !st.Last.IsZero() {
		r.Deadline = st.Last.Local().AddDate(0, 0, m.cfg.Days)
	}
	return r
}
