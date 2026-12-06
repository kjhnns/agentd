//go:build !linux

package procgroup

// Without waitid WNOWAIT the leader cannot be held unreaped, so a group kill
// would not be reap-safe. Here cancel kills only the leader (os.Process.Kill
// is reap-safe) and the rest of the group is not killed.
func (c *Cmd) cancel() error { return c.Process.Kill() }

func (c *Cmd) holdExit() {}
