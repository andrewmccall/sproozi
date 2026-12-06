package gateway

// HeldRuns reports how many runs the guard holds, expired or not.
func HeldRuns(g *LeakGuard) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.runs)
}
