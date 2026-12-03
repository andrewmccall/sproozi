package a

import (
	"testing"
	"testing/synctest"
	"time"
)

func TestSleeps(t *testing.T) {
	time.Sleep(time.Millisecond) // want `time.Sleep in a test waits on the wall clock and flakes under load; wait for the condition \(a channel, or a testutil helper\) or run the test in synctest.Test`
	go func() {
		time.Sleep(time.Millisecond) // want `time.Sleep in a test`
	}()
	for i := 0; i < 3; time.Sleep(time.Millisecond) { // want `time.Sleep in a test`
		i++
	}
	sleep := time.Sleep // want `time.Sleep in a test`
	sleep(time.Millisecond)
	<-time.After(time.Millisecond)   // want `<-time.After on its own in a test is time.Sleep`
	(<-time.After(time.Millisecond)) // want `<-time.After on its own in a test is time.Sleep`
	helper()
}

// A helper called from a bubble is not lexically inside one, so the analyzer
// cannot tell it runs on the fake clock: move the sleep into the bubble.
func helper() {
	time.Sleep(time.Millisecond) // want `time.Sleep in a test`
}

func TestBubbleSleeps(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Second)
		<-time.After(time.Second)
		go func() { time.Sleep(time.Second) }()
		t.Run("nested", func(t *testing.T) { time.Sleep(time.Second) })
		helper()
	})
}

func TestFuncLitNotPassedToSynctest(t *testing.T) {
	f := func() { time.Sleep(time.Millisecond) } // want `time.Sleep in a test`
	synctest.Test(t, func(t *testing.T) { f() })
}

// A bounded wait for a condition is what the message asks for.
func TestWaitingIsAllowed(t *testing.T) {
	done := make(chan struct{})
	go close(done)
	select {
	case <-done:
	case <-time.After(time.Minute):
		t.Fatal("never done")
	}
	<-done
}
