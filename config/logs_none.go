//go:build no_logs

package config

type Logs struct {
}

// Validate is a no-op when logs support is disabled via the no_logs build tag.
func (l *Logs) Validate() error {
	return nil
}

func (*Logs) defaults()      {}
func (l Logs) Enabled() bool { return false }
