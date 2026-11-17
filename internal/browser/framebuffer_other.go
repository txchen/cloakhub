//go:build !linux

package browser

// releaseXvfbFramebuffer is a no-op where Xvfb's System V framebuffer does not apply.
func releaseXvfbFramebuffer(shmid, creatorPid int) error { return nil }
