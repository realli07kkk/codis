// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

//go:build linux

package proxy

import (
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"github.com/CodisLabs/codis/pkg/utils/errors"
)

// epollPoller is the production readiness source: one level-triggered epoll
// instance per reactor plus an eventfd used by Notify, so a slow-path worker or
// an acceptor goroutine can wake the owning reactor without a pipe.
//
// epfd/wake are atomic because Notify may run on any goroutine and Close may
// race it, while every other operation runs on the reactor goroutine.
type epollPoller struct {
	epfd  atomic.Int32
	wake  atomic.Int32
	evs   []unix.EpollEvent
	ready map[int]uint32
}

func newPlatformPoller() (reactorPoller, error) {
	return newEpollPoller()
}

func newEpollPoller() (*epollPoller, error) {
	epfd, err := unix.EpollCreate1(unix.EPOLL_CLOEXEC)
	if err != nil {
		return nil, errors.Trace(err)
	}
	wake, err := unix.Eventfd(0, unix.EFD_NONBLOCK|unix.EFD_CLOEXEC)
	if err != nil {
		unix.Close(epfd)
		return nil, errors.Trace(err)
	}
	p := &epollPoller{
		evs:   make([]unix.EpollEvent, 512),
		ready: make(map[int]uint32),
	}
	p.epfd.Store(int32(epfd))
	p.wake.Store(int32(wake))
	if err := unix.EpollCtl(epfd, unix.EPOLL_CTL_ADD, wake,
		&unix.EpollEvent{Events: unix.EPOLLIN, Fd: int32(wake)}); err != nil {
		unix.Close(wake)
		unix.Close(epfd)
		return nil, errors.Trace(err)
	}
	return p, nil
}

func epollMask(read, write bool) uint32 {
	var mask uint32
	if read {
		mask |= unix.EPOLLIN
	}
	if write {
		mask |= unix.EPOLLOUT
	}
	return mask
}

func (p *epollPoller) update(fd int, mask uint32) error {
	old, registered := p.ready[fd]
	switch {
	case !registered && mask == 0:
		return nil
	case !registered:
		if err := unix.EpollCtl(int(p.epfd.Load()), unix.EPOLL_CTL_ADD, fd,
			&unix.EpollEvent{Events: mask, Fd: int32(fd)}); err != nil {
			return errors.Trace(err)
		}
		p.ready[fd] = mask
		return nil
	case mask == 0:
		delete(p.ready, fd)
		if err := unix.EpollCtl(int(p.epfd.Load()), unix.EPOLL_CTL_DEL, fd, nil); err != nil {
			if err == unix.ENOENT || err == unix.EBADF {
				return nil
			}
			return errors.Trace(err)
		}
		return nil
	case mask == old:
		return nil
	default:
		if err := unix.EpollCtl(int(p.epfd.Load()), unix.EPOLL_CTL_MOD, fd,
			&unix.EpollEvent{Events: mask, Fd: int32(fd)}); err != nil {
			return errors.Trace(err)
		}
		p.ready[fd] = mask
		return nil
	}
}

func (p *epollPoller) Add(conn *reactorConn, read, write bool) error {
	return p.update(conn.fd, epollMask(read, write))
}

func (p *epollPoller) Mod(conn *reactorConn, read, write bool) error {
	return p.update(conn.fd, epollMask(read, write))
}

func (p *epollPoller) Del(conn *reactorConn) error {
	if _, ok := p.ready[conn.fd]; !ok {
		return nil
	}
	delete(p.ready, conn.fd)
	// Del is idempotent: the descriptor may already have been removed by the
	// kernel (ENOENT) or closed (EBADF). Neither is an error worth surfacing.
	if err := unix.EpollCtl(int(p.epfd.Load()), unix.EPOLL_CTL_DEL, conn.fd, nil); err != nil {
		if err == unix.ENOENT || err == unix.EBADF {
			return nil
		}
		return errors.Trace(err)
	}
	return nil
}

func (p *epollPoller) Wait(timeout time.Duration, out []reactorEvent) (int, error) {
	epfd := int(p.epfd.Load())
	if epfd < 0 {
		return 0, errPollerClosed
	}
	ms := int(timeout / time.Millisecond)
	if timeout > 0 && ms == 0 {
		ms = 1
	}
	n, err := unix.EpollWait(epfd, p.evs, ms)
	if err != nil {
		if err == unix.EINTR {
			return 0, nil
		}
		return 0, errors.Trace(err)
	}
	wake := int(p.wake.Load())
	evs := p.evs[:n]
	done := 0
	for i := range evs {
		fd := int(evs[i].Fd)
		if fd == wake {
			var buf [8]byte
			_, _ = unix.Read(wake, buf[:])
			continue
		}
		if done >= len(out) {
			break
		}
		mask := evs[i].Events
		out[done] = reactorEvent{
			fd:    fd,
			read:  mask&(unix.EPOLLIN|unix.EPOLLERR|unix.EPOLLHUP) != 0,
			write: mask&unix.EPOLLOUT != 0,
		}
		done++
	}
	return done, nil
}

func (p *epollPoller) Notify() error {
	wake := int(p.wake.Load())
	if wake < 0 {
		return nil
	}
	var buf [8]byte
	buf[0] = 1
	_, _ = unix.Write(wake, buf[:])
	return nil
}

func (p *epollPoller) Blocking() bool { return true }

func (p *epollPoller) Close() error {
	if w := p.wake.Swap(-1); w >= 0 {
		unix.Close(int(w))
	}
	if e := p.epfd.Swap(-1); e >= 0 {
		unix.Close(int(e))
	}
	return nil
}
