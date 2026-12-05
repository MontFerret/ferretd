package dap

import (
	"errors"

	"github.com/MontFerret/ferretd/internal/debug"
)

func (s *Server) closeLaunchResources(owned ownedSession, watch debug.Subscription) error {
	if watch.Cancel != nil {
		watch.Cancel()
	}

	return s.backend.closeLaunch(owned)
}

func (s *Server) retainRollback(err error) {
	s.stateMu.Lock()
	s.rollbackErr = errors.Join(s.rollbackErr, err)
	s.stateMu.Unlock()
}

func (s *Server) closeOwnedLaunch() error {
	s.stateMu.Lock()
	if s.ownedClosed {
		result := s.ownedCloseErr
		s.stateMu.Unlock()

		return result
	}

	s.ownedClosed = true
	owned, watch := s.owned, s.watch
	stop, done, interrupt := s.watchStop, s.watchDone, s.watchInterrupt
	s.stateMu.Unlock()

	if interrupt != nil {
		interrupt()
	}

	if stop != nil {
		close(stop)
	}

	if watch.Cancel != nil {
		watch.Cancel()
	}

	// Watch completion also acquires eventMu. Never join it while holding that
	// lock or while a request that needs interruption is still executing.
	if done != nil {
		<-done
	}

	s.eventMu.Lock()
	s.initialStop = nil
	s.breakpoints.finish()
	s.invalidateHandles("cleanup")
	s.eventMu.Unlock()
	result := s.closeLaunchResources(owned, watch)
	s.stateMu.Lock()
	s.ownedCloseErr = result
	s.stateMu.Unlock()

	return result
}

func (s *Server) cleanup() error {
	s.cleanupOnce.Do(func() {
		result := errors.Join(s.closeOwnedLaunch(), s.backend.close())
		s.stateMu.Lock()
		s.pendingLaunch = nil
		clear(s.queuedLaunches)
		clear(s.queuedVariables)
		s.cleanupErr = errors.Join(result, s.rollbackErr)
		s.stateMu.Unlock()
	})

	return s.cleanupErr
}
