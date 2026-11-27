// Command wsprobe connects over MQTT WebSocket, optionally subscribes and
// publishes, and prints received messages. Useful for checking Web MQTT auth
// and ACL because mosquitto_pub/sub only speak TCP MQTT.
package main

import (
	"flag"
	"fmt"
	"net/http"
	"os"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

func main() {
	url := flag.String("url", "ws://127.0.0.1:15675/ws", "broker WebSocket URL")
	user := flag.String("user", "dev0001", "username")
	pass := flag.String("pass", "pw123", "password")
	id := flag.String("id", "wsprobe", "client ID")
	sub := flag.String("sub", "", "topic filter to subscribe")
	pub := flag.String("pub", "", "topic to publish")
	msg := flag.String("msg", "", "publish payload")
	qos := flag.Int("qos", 1, "QoS")
	wait := flag.Duration("wait", 5*time.Second, "how long to wait for messages")
	origin := flag.String("origin", "", "optional Origin header, to imitate a browser")
	flag.Parse()

	got := make(chan string, 16)
	opts := mqtt.NewClientOptions().
		AddBroker(*url).
		SetClientID(*id).
		SetUsername(*user).
		SetPassword(*pass).
		SetCleanSession(true).
		SetConnectTimeout(10 * time.Second).
		SetDefaultPublishHandler(func(_ mqtt.Client, m mqtt.Message) {
			got <- fmt.Sprintf("%s %s", m.Topic(), m.Payload())
		}).
		SetConnectionLostHandler(func(_ mqtt.Client, err error) {
			fmt.Println("connection lost:", err)
		})

	if *origin != "" {
		opts.SetHTTPHeaders(http.Header{"Origin": []string{*origin}})
	}

	client := mqtt.NewClient(opts)
	token := client.Connect()
	if !token.WaitTimeout(10*time.Second) || token.Error() != nil {
		fmt.Println("connect failed:", token.Error())
		os.Exit(1)
	}
	defer client.Disconnect(100)
	fmt.Println("connected", *url, "as", *user)

	if *sub != "" {
		token = client.Subscribe(*sub, byte(*qos), nil)
		if !token.WaitTimeout(10*time.Second) || token.Error() != nil {
			fmt.Println("subscribe failed:", token.Error())
			os.Exit(1)
		}
		fmt.Println("subscribed", *sub)
	}
	if *pub != "" {
		token = client.Publish(*pub, byte(*qos), false, *msg)
		if !token.WaitTimeout(10*time.Second) || token.Error() != nil {
			fmt.Println("publish failed:", token.Error())
			os.Exit(1)
		}
		fmt.Println("published", *pub)
	}

	deadline := time.After(*wait)
	var count int
	for {
		select {
		case m := <-got:
			count++
			fmt.Println("received:", m)
		case <-deadline:
			if count == 0 && (*sub != "" || *pub != "") {
				fmt.Println("no message received")
				os.Exit(1)
			}
			return
		}
	}
}
