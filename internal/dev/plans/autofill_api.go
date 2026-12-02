package plans

// AutofillInput is a ready read plus the session whose spend cap applies ("" checks the day cap only).
type AutofillInput struct {
	ReadyInput
	Session string
}

// AutofillResult names each task sent ("<plan-slug> <id>") and each held back with why; Lines are its notices.
type AutofillResult struct {
	Sent, Held, Lines []string
}
