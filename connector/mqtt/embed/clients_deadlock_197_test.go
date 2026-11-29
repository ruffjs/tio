package embed

import (
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"

	mqtt "github.com/wind-c/comqtt/v2/mqtt"
)

// Regression for comqtt #197: GetByListener holds RLock and then calls Len(),
// which takes RLock again. If a writer starts waiting between the two calls,
// the second RLock blocks and the writer waits for the first RLock forever.
func TestComqttClientsGetByListenerDeadlock197(t *testing.T) {
	const (
		workers    = 32
		iterations = 2000
	)

	clients := mqtt.NewClients()
	done := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				clients.GetByListener("tcp")
			}
		}()
		go func(id int) {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				clients.Delete(fmt.Sprintf("c-%d-%d", id, j))
			}
		}(i)
	}
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		buf := make([]byte, 1<<20)
		n := runtime.Stack(buf, true)
		t.Fatalf("deadlock in comqtt Clients.GetByListener (#197)\n%s", buf[:n])
	}
}
