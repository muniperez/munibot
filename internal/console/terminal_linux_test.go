package console

import (
	"context"
	"regexp"
	"strconv"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestTerminalKillsSetsidDescendantOnDisconnect(t *testing.T) {
	f := newTermFixture(t, LoginCommand{Executable: "/bin/sh",
		Args: []string{"-c", `setsid sh -c 'echo gc=$$; exec sleep 300' & wait`}}, time.Minute)
	f.owner()
	c := f.dialOK(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	re := regexp.MustCompile(`gc=(\d+)`)
	var out string
	for !re.MatchString(out) {
		_, data, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("read: %v (out %q)", err, out)
		}
		out += string(data)
	}
	gc, _ := strconv.Atoi(re.FindStringSubmatch(out)[1])
	leader := f.activePID()
	if sid, _ := unix.Getsid(gc); sid != gc {
		t.Fatalf("grandchild %d did not setsid (sid %d)", gc, sid)
	}
	_ = c.CloseNow()
	f.waitIdle(t)
	deadline := time.Now().Add(5 * time.Second)
	for alive(gc) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if alive(leader) || alive(gc) {
		t.Fatalf("setsid descendant survived: leader=%v gc=%v", alive(leader), alive(gc))
	}
}
