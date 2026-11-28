package debug

import "errors"

type (
	lostConnection chan struct{}

	delayedConnection struct {
		lostConnection
		notify chan struct{}
	}
)

func (c delayedConnection) ConnectionDone() <-chan struct{} { return c.notify }

func (c lostConnection) ConnectionDone() <-chan struct{} { return c }
func (c lostConnection) ConnectionError() error {
	select {
	case <-c:
		return errors.New("application disconnected")
	default:
		return nil
	}
}
