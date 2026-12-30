package swarm

import "encoding/json"

// UnmarshalJSON distinguishes absent or null host readings from measured zero.
// Scope this to host.info so persisted watchdog snapshots keep their format.
func (h *HostInfo) UnmarshalJSON(data []byte) error {
	type hostInfo HostInfo
	// Decode into h to retain discovery defaults set by the legacy ping path.
	wire := struct {
		*hostInfo
		Hardware *struct {
			HostHardwareProfile
			DiskFree *float64 `json:"diskFreeGb"`
		} `json:"hardware"`
		Watchdog *struct {
			HardwareSnapshot
			CPU      *float64 `json:"cpuPercent"`
			RAMFree  *float64 `json:"ramFreeGb"`
			DiskFree *float64 `json:"diskFreeGb"`
		} `json:"watchdog"`
	}{hostInfo: (*hostInfo)(h)}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	// The renderer and model use a positive total to identify a known pair.
	setFree := func(reading *float64, free, total *float64) {
		if reading == nil {
			*total = 0
		} else {
			*free = *reading
		}
	}
	h.Hardware, h.Watchdog = nil, nil
	if p := wire.Hardware; p != nil {
		h.Hardware = &p.HostHardwareProfile
		setFree(p.DiskFree, &p.DiskFreeGB, &p.DiskTotalGB)
	}
	if w := wire.Watchdog; w != nil {
		h.Watchdog = &w.HardwareSnapshot
		if w.CPU == nil {
			w.CPUUnknown = true
		} else {
			w.CPUPercent = *w.CPU
		}
		setFree(w.RAMFree, &w.RAMFreeGB, &w.RAMTotalGB)
		setFree(w.DiskFree, &w.DiskFreeGB, &w.DiskTotalGB)
	}
	return nil
}
