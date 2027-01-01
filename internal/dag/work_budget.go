package dag

var processWorkBudget = newWorkBudgetCoordinator(DefaultWorkBytes)

func driverWorkBudget(workBytes int64) *workBudgetCoordinator {
	if workBytes == DefaultWorkBytes {
		return processWorkBudget
	}
	return newWorkBudgetCoordinator(workBytes)
}

func (h *testRunHost) WorkBudgetBytes() int64 {
	if h == nil || h.d == nil {
		return 0
	}
	return h.d.memory.WorkBytes
}
