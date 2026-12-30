package lease

// Telemetry applies the same liveness rules as Status to a private copy.
// It never takes the lease lock or saves the filtered state. Counts are
// unknown on error. A readable pause map is returned even if state is corrupt.
func Telemetry(root string) (active, waiters int, paused map[string]string, err error) {
	m, err := Open(root)
	if err != nil {
		return 0, 0, nil, err
	}
	ov, err := m.loadOverrides()
	if err != nil {
		return 0, 0, nil, err
	}
	st, err := m.loadState()
	if err != nil {
		return 0, 0, ov.Paused, err
	}
	m.reapLeases(&st, m.nowSec())
	m.reapWaiters(&st)
	return len(st.Leases), len(st.Waiters), ov.Paused, nil
}
