package accounts

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"syscall"
)

var (
	ErrOwnerHeld   = errors.New("accounts: owner lock is held")
	ErrCoordinator = errors.New("accounts: use the owner's Lifecycle coordinator")
)

// Owner holds the exclusive process lock. Never copy an Owner.
// Close waits for executing coordinator operations before releasing the lock.
type Owner struct {
	mu        sync.Mutex
	cond      *sync.Cond
	file      *os.File
	root      string
	closing   bool
	active    int
	lifecycle *Lifecycle
}

// AcquireOwner locks root/owner.lock without waiting. Never remove that file.
func AcquireOwner(root string) (*Owner, error) {
	if root == "" {
		return nil, ErrInvalid
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(root, "owner.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, ErrOwnerHeld
		}
		return nil, err
	}
	o := &Owner{file: f, root: root}
	o.cond = sync.NewCond(&o.mu)
	return o, nil
}

func (o *Owner) retain() (func(), error) {
	if o == nil {
		return nil, ErrUnauthorized
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.file == nil || o.closing {
		return nil, ErrUnauthorized
	}
	o.active++
	return func() {
		o.mu.Lock()
		o.active--
		o.cond.Broadcast()
		o.mu.Unlock()
	}, nil
}

// Close is idempotent. Call it after stopping traffic and closing account files.
// Do not call it from a lease callback or another coordinator operation.
func (o *Owner) Close() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.file == nil {
		return nil
	}
	o.closing = true
	for o.active != 0 {
		o.cond.Wait()
	}
	if o.file == nil {
		return nil
	}
	err := o.file.Close()
	o.file = nil
	o.cond.Broadcast()
	return err
}
