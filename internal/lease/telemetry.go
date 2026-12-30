package lease

// Telemetry reads the last persisted counts and pauses without locking or
// probing processes. Stale entries remain visible until normal maintenance.
// Read each file independently so a failed read only loses its own metrics.
func Telemetry(root string) (active, waiters int, paused map[string]string) {
	m, err := Open(root)
	if err != nil {
		return 0, 0, nil
	}
	st, _ := m.loadState()
	ov, _ := m.loadOverrides()
	return len(st.Leases), len(st.Waiters), ov.Paused
}
