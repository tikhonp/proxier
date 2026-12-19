package jobs

import (
	"context"
	"time"
)

func (s *System) SetJitter(fn func(time.Duration) time.Duration) { s.jitter = fn }
func (s *System) NextRun(c Schedule, now time.Time) time.Time {
	return s.next(context.Background(), c, now)
}
func (s *System) SetTick(name string, at time.Time) {
	s.mu.Lock()
	s.started, s.ticks[name] = true, at
	s.mu.Unlock()
}
func (s *System) OpenSecretsForTest(id int64, blob []byte) (map[string]string, error) {
	return s.openSecrets(id, blob)
}
