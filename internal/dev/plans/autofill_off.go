//go:build !autofill

package plans

// Autofill is compiled out by default (owner, 2026-12-02); `go build -tags autofill` links the real one in autofill.go.
func Autofill(AutofillInput) AutofillResult { return AutofillResult{} }
