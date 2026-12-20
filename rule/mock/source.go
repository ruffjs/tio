package mock

import (
	"log/slog"
	"sync"

	"github.com/stretchr/testify/mock"
	"ruff.io/tio/rule/model"
	"ruff.io/tio/rule/source"
)

func NewSource(name string) *SrcMock {
	return &SrcMock{
		name:     name,
		handlers: make(map[string]source.MsgHander),
	}
}

var _ source.Source = &SrcMock{}

type SrcMock struct {
	mock.Mock
	name     string
	mu       sync.RWMutex
	handlers map[string]source.MsgHander
}

// Status implements source.Source.
func (s *SrcMock) Status() model.StatusInfo {
	panic("unimplemented")
}

func (s *SrcMock) Name() string {
	return s.name
}

func (s *SrcMock) MockMsg(msg source.Msg) {
	s.mu.RLock()
	handlers := make([]source.MsgHander, 0, len(s.handlers))
	for _, m := range s.handlers {
		handlers = append(handlers, m)
	}
	s.mu.RUnlock()
	for _, m := range handlers {
		m(msg)
	}
}

func (s *SrcMock) OnMsg(ruleName string, h source.MsgHander) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if h == nil {
		delete(s.handlers, ruleName)
		return
	}
	s.handlers[ruleName] = h
}

func (s *SrcMock) Start() error {
	slog.Info("Moke rule source start invoked")
	r := s.Called()
	return r.Get(0).(error)
}

func (s *SrcMock) Stop() {
	slog.Info("Moke rule source stop invoked")
	s.Called()
}

func (s *SrcMock) Type() string {
	return "mock"
}
