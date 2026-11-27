// Command authallow is a throwaway RabbitMQ HTTP auth backend that allows
// every request. It is only for broker-side load tests that need to remove the
// Tio auth/presence path from the measurement.
package main

import (
	"log"
	"net/http"
)

func main() {
	mux := http.NewServeMux()
	for _, p := range []string{"/auth/user", "/auth/vhost", "/auth/resource", "/auth/topic"} {
		mux.HandleFunc(p, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("allow"))
		})
	}
	log.Println("authallow listening :18080")
	log.Fatal(http.ListenAndServe(":18080", mux))
}
