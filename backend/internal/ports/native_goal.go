package ports

import "context"

// NativeGoalNudgeResult is the verified provider-native goal state.
type NativeGoalNudgeResult struct {
	ThreadID  string `json:"threadId"`
	Objective string `json:"objective"`
	Status    string `json:"status"`
	Changed   bool   `json:"changed"`
}

// NativeGoal is the provider-owned objective on a native conversation thread.
// Status is provider vocabulary (for example active, paused, or complete).
type NativeGoal struct {
	ThreadID  string
	Objective string
	Status    string
}

// NativeGoalController exposes a provider's first-class native goal API. It
// must address only the supplied existing thread and must not send a turn.
type NativeGoalController interface {
	GetNativeGoal(context.Context, string) (*NativeGoal, error)
	SetNativeGoal(context.Context, string, string, string) error
}
