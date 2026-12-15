package app

// Fire-and-forget notices through safeGo (a panic is logged, never fatal).
// The arguments are evaluated at the call, exactly like `go notifyX(...)`.

func goNotifyOk(title, message string) {
	safeGo("ntfy ok", func() { notifyOk(title, message) })
}

func goNotifyFail(title, message string) {
	safeGo("ntfy fail", func() { notifyFail(title, message) })
}

func goNotifyAgents(title, message string) {
	safeGo("ntfy agents", func() { notifyAgents(title, message) })
}
