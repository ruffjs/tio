package cluster_test

import (
	"bufio"
	"encoding/base64"
	"encoding/binary"
	"encoding/json/v2"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ruff.io/tio/connector/cluster"
	"ruff.io/tio/connector/mqtt/embed"
)

func wireReadPacket(t *testing.T, r *bufio.Reader) byte {
	t.Helper()
	header, err := r.ReadByte()
	require.NoError(t, err)
	size, scale := 0, 1
	for {
		b, err := r.ReadByte()
		require.NoError(t, err)
		size += int(b&127) * scale
		if b < 128 {
			break
		}
		scale *= 128
		require.Less(t, scale, 128*128*128*128)
	}
	_, err = io.ReadFull(r, make([]byte, size))
	require.NoError(t, err)
	return header
}

func wireExpectNoPacket(t *testing.T, c net.Conn, r *bufio.Reader, wait time.Duration) {
	t.Helper()
	require.NoError(t, c.SetReadDeadline(time.Now().Add(wait)))
	defer func() { _ = c.SetReadDeadline(time.Now().Add(4 * time.Second)) }()
	b, err := r.ReadByte()
	if err == nil {
		t.Fatalf("expected no duplicate packet, got fixed header 0x%02x", b)
	}
	ne, ok := err.(net.Error)
	require.True(t, ok && ne.Timeout(), "expected read timeout, got: %v", err)
}

func wireSendPacket(t *testing.T, c net.Conn, header byte, body []byte) {
	t.Helper()
	require.Less(t, len(body), 128)
	_, err := c.Write(append([]byte{header, byte(len(body))}, body...))
	require.NoError(t, err)
}

func wireUTF8(value string) []byte {
	return append([]byte{byte(len(value) >> 8), byte(len(value))}, value...)
}

func wireConnectMQTT5(t *testing.T, port int, id string) (net.Conn, *bufio.Reader) {
	t.Helper()
	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 3*time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	require.NoError(t, c.SetDeadline(time.Now().Add(5*time.Second)))
	connect := []byte{0, 4, 'M', 'Q', 'T', 'T', 5, 0xc2, 0, 30, 0}
	connect = append(connect, wireUTF8(id)...)
	connect = append(connect, wireUTF8(id)...)
	connect = append(connect, wireUTF8("public")...)
	wireSendPacket(t, c, 0x10, connect)
	r := bufio.NewReader(c)
	require.Equal(t, byte(0x20), wireReadPacket(t, r))
	return c, r
}

func wireConnectMQTT311(t *testing.T, port int, id string) (net.Conn, *bufio.Reader) {
	t.Helper()
	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 3*time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	require.NoError(t, c.SetDeadline(time.Now().Add(5*time.Second)))
	connect := []byte{0, 4, 'M', 'Q', 'T', 'T', 4, 0xc2, 0, 30}
	connect = append(connect, wireUTF8(id)...)
	connect = append(connect, wireUTF8(id)...)
	connect = append(connect, wireUTF8("public")...)
	wireSendPacket(t, c, 0x10, connect)
	r := bufio.NewReader(c)
	require.Equal(t, byte(0x20), wireReadPacket(t, r))
	return c, r
}

func wireSubscribeMQTT5(t *testing.T, c net.Conn, r *bufio.Reader, topic string, options byte) {
	t.Helper()
	body := append([]byte{0, 1, 0}, wireUTF8(topic)...)
	wireSendPacket(t, c, 0x82, append(body, options))
	require.Equal(t, byte(0x90), wireReadPacket(t, r))
}

func wireSubscribeMQTT311(t *testing.T, c net.Conn, r *bufio.Reader, topic string, qos byte) {
	t.Helper()
	body := append([]byte{0, 1}, wireUTF8(topic)...)
	wireSendPacket(t, c, 0x82, append(body, qos))
	require.Equal(t, byte(0x90), wireReadPacket(t, r))
}

// Wire-protocol regression 1: MQTT 5 Retain As Published (RAP=1 and RAP=0) and
// MQTT 3.1.1 live RETAIN flag semantics must be preserved identically on both
// the origin node and peer nodes, with live delivery occurring exactly once.
func TestWireRetained_RetainAsPublishedOriginAndPeer(t *testing.T) {
	env := startTwoNodeEnv(t, "dual")
	nodeA, nodeB := env.nodes[0], env.nodes[1]
	const topic = "review/retain-as-published"

	// Origin node A subscribers: MQTT 5 RAP=1, MQTT 5 RAP=0, MQTT 3.1.1
	subA5RAP1, rA5RAP1 := wireConnectMQTT5(t, nodeA.mqttPort, "wire-a-rap1")
	wireSubscribeMQTT5(t, subA5RAP1, rA5RAP1, topic, 0x08) // QoS 0, RAP=1

	subA5RAP0, rA5RAP0 := wireConnectMQTT5(t, nodeA.mqttPort, "wire-a-rap0")
	wireSubscribeMQTT5(t, subA5RAP0, rA5RAP0, topic, 0x00) // QoS 0, RAP=0

	subA311, rA311 := wireConnectMQTT311(t, nodeA.mqttPort, "wire-a-v311")
	wireSubscribeMQTT311(t, subA311, rA311, topic, 0x01)

	// Peer node B subscribers: MQTT 5 RAP=1, MQTT 5 RAP=0, MQTT 3.1.1
	subB5RAP1, rB5RAP1 := wireConnectMQTT5(t, nodeB.mqttPort, "wire-b-rap1")
	wireSubscribeMQTT5(t, subB5RAP1, rB5RAP1, topic, 0x08) // QoS 0, RAP=1

	subB5RAP0, rB5RAP0 := wireConnectMQTT5(t, nodeB.mqttPort, "wire-b-rap0")
	wireSubscribeMQTT5(t, subB5RAP0, rB5RAP0, topic, 0x00) // QoS 0, RAP=0

	subB311, rB311 := wireConnectMQTT311(t, nodeB.mqttPort, "wire-b-v311")
	wireSubscribeMQTT311(t, subB311, rB311, topic, 0x01)

	// Client publishes RETAIN=1 QoS 1 on Node A.
	pub := connectDevice(t, nodeA.mqttPort, "wire-rap-pub", "wire-rap-pub")
	tok := pub.Publish(topic, 1, true, "value")
	require.True(t, tok.WaitTimeout(3*time.Second))
	require.NoError(t, tok.Error())

	// Origin node A assertions: RAP=1 keeps RETAIN=1; RAP=0 & MQTT 3.1.1 clear RETAIN=0.
	hdrA5RAP1 := wireReadPacket(t, rA5RAP1)
	require.Equal(t, byte(0x30), hdrA5RAP1&0xf0)
	require.Equal(t, byte(1), hdrA5RAP1&1, "origin MQTT 5 RAP=1 must preserve RETAIN=1")

	hdrA5RAP0 := wireReadPacket(t, rA5RAP0)
	require.Equal(t, byte(0x30), hdrA5RAP0&0xf0)
	require.Equal(t, byte(0), hdrA5RAP0&1, "origin MQTT 5 RAP=0 must clear RETAIN=0 on live delivery")

	hdrA311 := wireReadPacket(t, rA311)
	require.Equal(t, byte(0x30), hdrA311&0xf0)
	require.Equal(t, byte(0), hdrA311&1, "origin MQTT 3.1.1 must clear RETAIN=0 on live delivery")

	// Peer node B assertions: identical RAP=1, RAP=0, and MQTT 3.1.1 semantics.
	hdrB5RAP1 := wireReadPacket(t, rB5RAP1)
	require.Equal(t, byte(0x30), hdrB5RAP1&0xf0)
	require.Equal(t, byte(1), hdrB5RAP1&1, "peer MQTT 5 RAP=1 must preserve RETAIN=1")

	hdrB5RAP0 := wireReadPacket(t, rB5RAP0)
	require.Equal(t, byte(0x30), hdrB5RAP0&0xf0)
	require.Equal(t, byte(0), hdrB5RAP0&1, "peer MQTT 5 RAP=0 must clear RETAIN=0 on live delivery")

	hdrB311 := wireReadPacket(t, rB311)
	require.Equal(t, byte(0x30), hdrB311&0xf0)
	require.Equal(t, byte(0), hdrB311&1, "peer MQTT 3.1.1 must clear RETAIN=0 on live delivery")

	// Live delivery must be strictly once on both origin and peer nodes.
	wireExpectNoPacket(t, subA5RAP1, rA5RAP1, 200*time.Millisecond)
	wireExpectNoPacket(t, subA5RAP0, rA5RAP0, 100*time.Millisecond)
	wireExpectNoPacket(t, subA311, rA311, 100*time.Millisecond)
	wireExpectNoPacket(t, subB5RAP1, rB5RAP1, 100*time.Millisecond)
	wireExpectNoPacket(t, subB5RAP0, rB5RAP0, 100*time.Millisecond)
	wireExpectNoPacket(t, subB311, rB311, 100*time.Millisecond)
}

// Wire-protocol regression 2: Retained publish QoS (0, 1, 2) must be preserved
// across TIO_RETAINED KV sync, origin & peer replay, node restart snapshot
// recovery, and subscriber QoS capping; server PublishRetained keeps default
// QoS 1, and legacy KV entries without a qos field default to QoS 1 while
// explicit qos=0 stays QoS 0.
func TestWireRetained_QoSPreservedAcrossOriginPeerRestartAndLegacyKV(t *testing.T) {
	env := startTwoNodeEnv(t, "dual")
	nodeA, nodeB := env.nodes[0], env.nodes[1]

	assertReplayQoS := func(t *testing.T, port int, subID, topic string, subQoS, wantQoS byte) {
		t.Helper()
		c, r := wireConnectMQTT5(t, port, subID)
		wireSubscribeMQTT5(t, c, r, topic, subQoS)
		hdr := wireReadPacket(t, r)
		require.Equal(t, byte(0x30), hdr&0xf0)
		require.Equal(t, byte(1), hdr&1, "retained replay must set RETAIN=1")
		require.Equal(t, wantQoS, (hdr>>1)&3, "topic=%s subQoS=%d", topic, subQoS)
	}

	pub := connectDevice(t, nodeA.mqttPort, "wire-qos-pub", "wire-qos-pub")
	drainQoS0 := func() {
		barrier := pub.Publish("review/wire-barrier", 1, false, "barrier")
		require.True(t, barrier.WaitTimeout(3*time.Second))
		require.NoError(t, barrier.Error())
	}

	// 1. Client publishes retained QoS 0 -> replay must NOT upgrade to QoS 1 on A or B.
	const topicQ0 = "review/retain-qos-0"
	tok := pub.Publish(topicQ0, 0, true, "v-qos0")
	require.True(t, tok.WaitTimeout(3*time.Second))
	require.NoError(t, tok.Error())
	drainQoS0()

	kv, err := env.natsSrv.JetStream().KeyValue(cluster.BucketRetained)
	require.NoError(t, err)
	var revQ0 uint64
	require.Eventually(t, func() bool {
		e, err := kv.Get(cluster.EncodeRetainedKey(topicQ0))
		if err == nil {
			revQ0 = e.Revision()
			return nodeA.conn.RetainedAppliedRevForTest(topicQ0) >= revQ0 &&
				nodeB.conn.RetainedAppliedRevForTest(topicQ0) >= revQ0
		}
		return false
	}, 5*time.Second, 10*time.Millisecond)

	assertReplayQoS(t, nodeA.mqttPort, "sub-q0-a", topicQ0, 1, 0)
	assertReplayQoS(t, nodeB.mqttPort, "sub-q0-b", topicQ0, 1, 0)

	// 2. Client publishes retained QoS 1 -> replay QoS 1 for subQoS=1, capped to QoS 0 for subQoS=0.
	const topicQ1 = "review/retain-qos-1"
	tok = pub.Publish(topicQ1, 1, true, "v-qos1")
	require.True(t, tok.WaitTimeout(3*time.Second))
	require.NoError(t, tok.Error())
	require.Eventually(t, func() bool {
		return nodeB.conn.RetainedAppliedRevForTest(topicQ1) > 0
	}, 5*time.Second, 10*time.Millisecond)

	assertReplayQoS(t, nodeA.mqttPort, "sub-q1-a1", topicQ1, 1, 1)
	assertReplayQoS(t, nodeB.mqttPort, "sub-q1-b1", topicQ1, 1, 1)
	assertReplayQoS(t, nodeA.mqttPort, "sub-q1-a0", topicQ1, 0, 0)
	assertReplayQoS(t, nodeB.mqttPort, "sub-q1-b0", topicQ1, 0, 0)

	// 3. Client publishes retained QoS 2 -> replay QoS 2 for subQoS=2, capped to QoS 1 for subQoS=1.
	const topicQ2 = "review/retain-qos-2"
	tok = pub.Publish(topicQ2, 2, true, "v-qos2")
	require.True(t, tok.WaitTimeout(3*time.Second))
	require.NoError(t, tok.Error())
	require.Eventually(t, func() bool {
		return nodeB.conn.RetainedAppliedRevForTest(topicQ2) > 0
	}, 5*time.Second, 10*time.Millisecond)

	assertReplayQoS(t, nodeA.mqttPort, "sub-q2-a2", topicQ2, 2, 2)
	assertReplayQoS(t, nodeB.mqttPort, "sub-q2-b2", topicQ2, 2, 2)
	assertReplayQoS(t, nodeA.mqttPort, "sub-q2-a1", topicQ2, 1, 1)
	assertReplayQoS(t, nodeB.mqttPort, "sub-q2-b1", topicQ2, 1, 1)

	// 4. Server PublishRetained keeps default QoS 1.
	const topicSrv = "review/retain-server-default"
	require.NoError(t, nodeA.conn.PublishRetained(topicSrv, []byte("srv-default")))
	require.Eventually(t, func() bool {
		return nodeB.conn.RetainedAppliedRevForTest(topicSrv) > 0
	}, 5*time.Second, 10*time.Millisecond)
	assertReplayQoS(t, nodeA.mqttPort, "sub-srv-a", topicSrv, 1, 1)
	assertReplayQoS(t, nodeB.mqttPort, "sub-srv-b", topicSrv, 1, 1)

	// 5. Legacy KV entry written WITHOUT a "qos" field defaults to QoS 1
	// (distinct from explicit "qos":0 above).
	const topicLegacy = "review/retain-legacy-no-qos"
	legacyJSON := fmt.Sprintf(`{"topic":%q,"payload":%q,"originNodeId":"legacy-node","updatedAtUs":%d}`,
		topicLegacy, base64.StdEncoding.EncodeToString([]byte("legacy-val")), time.Now().UnixMicro())
	legacyRev, err := kv.Put(cluster.EncodeRetainedKey(topicLegacy), []byte(legacyJSON))
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return nodeA.conn.RetainedAppliedRevForTest(topicLegacy) >= legacyRev &&
			nodeB.conn.RetainedAppliedRevForTest(topicLegacy) >= legacyRev
	}, 5*time.Second, 10*time.Millisecond)
	assertReplayQoS(t, nodeA.mqttPort, "sub-leg-a", topicLegacy, 1, 1)
	assertReplayQoS(t, nodeB.mqttPort, "sub-leg-b", topicLegacy, 1, 1)

	// 6. Node restart / fresh node joining TIO_RETAINED snapshot preserves exact
	// QoS 0, QoS 1, QoS 2, and legacy default QoS 1!
	nodeC := startClusterNode(t, env.natsURL, env.db, "node-c-restart", "dual")
	assertReplayQoS(t, nodeC.mqttPort, "sub-c-q0", topicQ0, 1, 0)
	assertReplayQoS(t, nodeC.mqttPort, "sub-c-q1", topicQ1, 1, 1)
	assertReplayQoS(t, nodeC.mqttPort, "sub-c-q2", topicQ2, 2, 2)
	assertReplayQoS(t, nodeC.mqttPort, "sub-c-srv", topicSrv, 1, 1)
	assertReplayQoS(t, nodeC.mqttPort, "sub-c-leg", topicLegacy, 1, 1)
}

type parsedMQTT5Publish struct {
	header            byte
	topic             string
	payload           []byte
	payloadFormatFlag bool
	payloadFormat     byte
	hasMsgExpiry      bool
	msgExpiry         uint32
	contentType       string
	responseTopic     string
	correlationData   []byte
	userProps         []embed.UserProperty
	hasTopicAlias     bool
	topicAlias        uint16
}

func wireSendPacketLong(t *testing.T, c net.Conn, header byte, body []byte) {
	t.Helper()
	var rem []byte
	x := len(body)
	for {
		b := byte(x % 128)
		x /= 128
		if x > 0 {
			b |= 128
		}
		rem = append(rem, b)
		if x == 0 {
			break
		}
	}
	pkt := append([]byte{header}, rem...)
	pkt = append(pkt, body...)
	_, err := c.Write(pkt)
	require.NoError(t, err)
}

func wireReadMQTT5Publish(t *testing.T, r *bufio.Reader) parsedMQTT5Publish {
	t.Helper()
	header, err := r.ReadByte()
	require.NoError(t, err)
	require.Equal(t, byte(0x30), header&0xf0, "expected PUBLISH packet, got 0x%02x", header)

	size, scale := 0, 1
	for {
		b, err := r.ReadByte()
		require.NoError(t, err)
		size += int(b&127) * scale
		if b < 128 {
			break
		}
		scale *= 128
	}
	body := make([]byte, size)
	_, err = io.ReadFull(r, body)
	require.NoError(t, err)

	pos := 0
	tlen := int(binary.BigEndian.Uint16(body[pos : pos+2]))
	pos += 2
	topic := string(body[pos : pos+tlen])
	pos += tlen

	qos := (header >> 1) & 3
	if qos > 0 {
		pos += 2 // packet identifier
	}

	// Decode variable-byte property length.
	propLen, pscale := 0, 1
	for {
		b := body[pos]
		pos++
		propLen += int(b&127) * pscale
		if b < 128 {
			break
		}
		pscale *= 128
	}
	propEnd := pos + propLen
	out := parsedMQTT5Publish{header: header, topic: topic}
	for pos < propEnd {
		id := body[pos]
		pos++
		switch id {
		case 0x01: // Payload Format Indicator
			out.payloadFormatFlag = true
			out.payloadFormat = body[pos]
			pos++
		case 0x02: // Message Expiry Interval
			out.hasMsgExpiry = true
			out.msgExpiry = binary.BigEndian.Uint32(body[pos : pos+4])
			pos += 4
		case 0x03: // Content Type
			n := int(binary.BigEndian.Uint16(body[pos : pos+2]))
			pos += 2
			out.contentType = string(body[pos : pos+n])
			pos += n
		case 0x08: // Response Topic
			n := int(binary.BigEndian.Uint16(body[pos : pos+2]))
			pos += 2
			out.responseTopic = string(body[pos : pos+n])
			pos += n
		case 0x09: // Correlation Data
			n := int(binary.BigEndian.Uint16(body[pos : pos+2]))
			pos += 2
			out.correlationData = append([]byte(nil), body[pos:pos+n]...)
			pos += n
		case 0x23: // Topic Alias
			out.hasTopicAlias = true
			out.topicAlias = binary.BigEndian.Uint16(body[pos : pos+2])
			pos += 2
		case 0x26: // User Property
			klen := int(binary.BigEndian.Uint16(body[pos : pos+2]))
			pos += 2
			k := string(body[pos : pos+klen])
			pos += klen
			vlen := int(binary.BigEndian.Uint16(body[pos : pos+2]))
			pos += 2
			v := string(body[pos : pos+vlen])
			pos += vlen
			out.userProps = append(out.userProps, embed.UserProperty{Key: k, Val: v})
		default:
			t.Fatalf("unexpected MQTT 5 property id 0x%02x in PUBLISH", id)
		}
	}
	out.payload = append([]byte(nil), body[propEnd:]...)
	return out
}

func buildMQTT5PublishProps(expiry uint32, contentType, respTopic string, corr []byte, users []embed.UserProperty, payloadFormat *byte, topicAlias uint16) []byte {
	var props []byte
	if payloadFormat != nil {
		props = append(props, 0x01, *payloadFormat)
	}
	if expiry > 0 {
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], expiry)
		props = append(props, 0x02)
		props = append(props, b[:]...)
	}
	if contentType != "" {
		props = append(props, 0x03)
		props = append(props, wireUTF8(contentType)...)
	}
	if respTopic != "" {
		props = append(props, 0x08)
		props = append(props, wireUTF8(respTopic)...)
	}
	if len(corr) > 0 {
		props = append(props, 0x09)
		props = append(props, byte(len(corr)>>8), byte(len(corr)))
		props = append(props, corr...)
	}
	if topicAlias > 0 {
		props = append(props, 0x23, byte(topicAlias>>8), byte(topicAlias))
	}
	for _, u := range users {
		props = append(props, 0x26)
		props = append(props, wireUTF8(u.Key)...)
		props = append(props, wireUTF8(u.Val)...)
	}
	return props
}

func wirePublishMQTT5(t *testing.T, c net.Conn, r *bufio.Reader, topic string, qos byte, retain bool, packetID uint16, props, payload []byte) {
	t.Helper()
	var hdr byte = 0x30 | (qos << 1)
	if retain {
		hdr |= 1
	}
	body := wireUTF8(topic)
	if qos > 0 {
		body = append(body, byte(packetID>>8), byte(packetID))
	}
	// Encode prop length (single byte for test sizes < 128).
	require.Less(t, len(props), 128)
	body = append(body, byte(len(props)))
	body = append(body, props...)
	body = append(body, payload...)
	wireSendPacketLong(t, c, hdr, body)
	if qos == 1 {
		require.Equal(t, byte(0x40), wireReadPacket(t, r))
	}
}

// MQTT 5 retained properties regression (converted from wire review + expanded):
// transferable PUBLISH properties (ContentType, PayloadFormat, ResponseTopic,
// CorrelationData, UserProperties, MessageExpiryInterval) are preserved on
// origin live/replay, peer live/replay, and restarted node snapshot replay;
// per-connection properties (TopicAlias) are excluded; MessageExpiryInterval
// forwards remaining time and is NOT reset on restart.
func TestWireRetained_MQTT5PropertiesOriginPeerAndRestart(t *testing.T) {
	env := startTwoNodeEnv(t, "dual")
	nodeA, nodeB := env.nodes[0], env.nodes[1]
	const topic = "review/retained-v5-properties"

	// Live MQTT 5 RAP=1 subscribers on Origin A and Peer B.
	liveA, rLiveA := wireConnectMQTT5(t, nodeA.mqttPort, "props-live-a")
	wireSubscribeMQTT5(t, liveA, rLiveA, topic, 0x08) // QoS 0, RAP=1
	liveB, rLiveB := wireConnectMQTT5(t, nodeB.mqttPort, "props-live-b")
	wireSubscribeMQTT5(t, liveB, rLiveB, topic, 0x08) // QoS 0, RAP=1

	pf := byte(1)
	wantUsers := []embed.UserProperty{
		{Key: "trace", Val: "t-123"},
		{Key: "env", Val: "prod"},
	}
	props := buildMQTT5PublishProps(60, "application/json", "reply/v5", []byte("corr-42"), wantUsers, &pf, 1)

	pub, pr := wireConnectMQTT5(t, nodeA.mqttPort, "wire-props-pub")
	wirePublishMQTT5(t, pub, pr, topic, 1, true, 1, props, []byte(`{"ok":true}`))

	assertProps := func(p parsedMQTT5Publish, maxExpiry uint32, label string) {
		t.Helper()
		require.Equal(t, byte(1), p.header&1, "%s: expected RETAIN=1", label)
		require.Equal(t, `{"ok":true}`, string(p.payload), "%s: payload", label)
		require.Equal(t, "application/json", p.contentType, "%s: contentType", label)
		require.True(t, p.payloadFormatFlag, "%s: payloadFormatFlag", label)
		require.Equal(t, byte(1), p.payloadFormat, "%s: payloadFormat", label)
		require.Equal(t, "reply/v5", p.responseTopic, "%s: responseTopic", label)
		require.Equal(t, []byte("corr-42"), p.correlationData, "%s: correlationData", label)
		require.Equal(t, wantUsers, p.userProps, "%s: userProps", label)
		require.False(t, p.hasTopicAlias, "%s: per-connection TopicAlias must not leak", label)
		require.True(t, p.hasMsgExpiry, "%s: MessageExpiryInterval must be present", label)
		require.Greater(t, p.msgExpiry, uint32(0), "%s: MessageExpiryInterval must be > 0", label)
		require.LessOrEqual(t, p.msgExpiry, maxExpiry, "%s: MessageExpiryInterval must reflect remaining time", label)
	}

	// Origin & Peer live deliveries (exact once each).
	assertProps(wireReadMQTT5Publish(t, rLiveA), 60, "origin-live")
	assertProps(wireReadMQTT5Publish(t, rLiveB), 60, "peer-live")
	wireExpectNoPacket(t, liveA, rLiveA, 150*time.Millisecond)
	wireExpectNoPacket(t, liveB, rLiveB, 100*time.Millisecond)

	// Origin & Peer retained replays.
	subA, rSubA := wireConnectMQTT5(t, nodeA.mqttPort, "props-replay-a")
	wireSubscribeMQTT5(t, subA, rSubA, topic, 0)
	assertProps(wireReadMQTT5Publish(t, rSubA), 60, "origin-replay")

	subB, rSubB := wireConnectMQTT5(t, nodeB.mqttPort, "props-replay-b")
	wireSubscribeMQTT5(t, subB, rSubB, topic, 0)
	assertProps(wireReadMQTT5Publish(t, rSubB), 60, "peer-replay")

	// Wait 2.1s, then bring up a freshly started Node C (snapshot recovery):
	// remaining MessageExpiryInterval must be <= 58 (NOT reset to 60!).
	time.Sleep(2100 * time.Millisecond)
	nodeC := startClusterNode(t, env.natsURL, env.db, "node-c-props-restart", "dual")
	subC, rSubC := wireConnectMQTT5(t, nodeC.mqttPort, "props-replay-c")
	wireSubscribeMQTT5(t, subC, rSubC, topic, 0)
	assertProps(wireReadMQTT5Publish(t, rSubC), 58, "restart-snapshot-replay")
}

// MQTT 5 retained expiry regression: an expired retained message must not be
// replayed on origin, peer, or a newly started/restarted node, and must not be
// re-timed on restart.
func TestWireRetained_MQTT5ExpiryDoesNotReplayOrResetOnRestart(t *testing.T) {
	env := startTwoNodeEnv(t, "dual")
	nodeA, nodeB := env.nodes[0], env.nodes[1]
	const topic = "review/retained-v5-short-expiry"

	props := buildMQTT5PublishProps(2, "text/plain", "", nil, nil, nil, 0)
	pub, pr := wireConnectMQTT5(t, nodeA.mqttPort, "wire-exp-pub")
	wirePublishMQTT5(t, pub, pr, topic, 1, true, 1, props, []byte("ephemeral"))

	require.Eventually(t, func() bool {
		return nodeB.conn.RetainedAppliedRevForTest(topic) > 0
	}, 5*time.Second, 10*time.Millisecond)

	// Before expiry: both A and B replay with ContentType="text/plain" and remaining expiry <= 2.
	subA1, rA1 := wireConnectMQTT5(t, nodeA.mqttPort, "exp-before-a")
	wireSubscribeMQTT5(t, subA1, rA1, topic, 0)
	gotA := wireReadMQTT5Publish(t, rA1)
	require.Equal(t, "text/plain", gotA.contentType)
	require.True(t, gotA.hasMsgExpiry && gotA.msgExpiry >= 1 && gotA.msgExpiry <= 2)

	subB1, rB1 := wireConnectMQTT5(t, nodeB.mqttPort, "exp-before-b")
	wireSubscribeMQTT5(t, subB1, rB1, topic, 0)
	gotB := wireReadMQTT5Publish(t, rB1)
	require.Equal(t, "text/plain", gotB.contentType)
	require.True(t, gotB.hasMsgExpiry && gotB.msgExpiry >= 1 && gotB.msgExpiry <= 2)

	// Wait past the 2s expiry interval.
	time.Sleep(2300 * time.Millisecond)

	// After expiry: neither A nor B may replay the expired retained message.
	subA2, rA2 := wireConnectMQTT5(t, nodeA.mqttPort, "exp-after-a")
	wireSubscribeMQTT5(t, subA2, rA2, topic, 0)
	wireExpectNoPacket(t, subA2, rA2, 250*time.Millisecond)

	subB2, rB2 := wireConnectMQTT5(t, nodeB.mqttPort, "exp-after-b")
	wireSubscribeMQTT5(t, subB2, rB2, topic, 0)
	wireExpectNoPacket(t, subB2, rB2, 250*time.Millisecond)

	// Newly started / restarted Node C loads TIO_RETAINED snapshot after expiry:
	// must NOT re-time or replay the expired entry.
	nodeC := startClusterNode(t, env.natsURL, env.db, "node-c-expired", "dual")
	subC, rC := wireConnectMQTT5(t, nodeC.mqttPort, "exp-after-c")
	wireSubscribeMQTT5(t, subC, rC, topic, 0)
	wireExpectNoPacket(t, subC, rC, 250*time.Millisecond)
}

// TestWireRetained_ExpiryBoundaryAndConcurrentReplace verifies that:
//  1. At the exact expiry boundary (now == ExpiresAtUnix), subscribing on a
//     cluster node skips the expired retained packet via comqtt's replay path
//     without extra OnSubscribe scanning or index mutation.
//  2. Replacing the expired topic from a peer node while comqtt's 1s expiry
//     ticker runs preserves the new value (both fresh expiring MQTT 5 and
//     non-expiring) across subsequent subscriptions.
func TestWireRetained_ExpiryBoundaryAndConcurrentReplace(t *testing.T) {
	cases := []struct {
		name       string
		newExpiry  uint32
		newCT      string
		newPayload string
	}{
		{
			name:       "replaced_by_fresh_expiring_v5_value",
			newExpiry:  60,
			newCT:      "application/vnd.fresh",
			newPayload: "fresh-v2",
		},
		{
			name:       "replaced_by_non_expiring_value",
			newExpiry:  0,
			newCT:      "application/vnd.permanent",
			newPayload: "permanent-v2",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := startTwoNodeEnv(t, "dual")
			nodeA, nodeB := env.nodes[0], env.nodes[1]
			topic := "review/retained-expiry-replace/" + tc.name

			// Publish an expiring retained packet (MessageExpiryInterval=1s) on Node A.
			oldProps := buildMQTT5PublishProps(1, "text/expired", "", nil, nil, nil, 0)
			pubA, prA := wireConnectMQTT5(t, nodeA.mqttPort, "race-old-pub")
			wirePublishMQTT5(t, pubA, prA, topic, 1, true, 1, oldProps, []byte("old-expired"))

			kv, err := env.natsSrv.JetStream().KeyValue(cluster.BucketRetained)
			require.NoError(t, err)
			entry, err := kv.Get(cluster.EncodeRetainedKey(topic))
			require.NoError(t, err)
			var envOld struct {
				ExpiresAtUnix int64 `json:"expiresAtUnix"`
			}
			require.NoError(t, json.Unmarshal(entry.Value(), &envOld))
			require.Greater(t, envOld.ExpiresAtUnix, int64(0))

			// Wait until exact expiry second (now == ExpiresAtUnix).
			for time.Now().Unix() < envOld.ExpiresAtUnix {
				time.Sleep(15 * time.Millisecond)
			}

			// Subscribing at the exact expiry boundary must NOT replay the expired message.
			subExp, rExp := wireConnectMQTT5(t, nodeA.mqttPort, "race-sub-expired")
			wireSubscribeMQTT5(t, subExp, rExp, topic, 0)
			wireExpectNoPacket(t, subExp, rExp, 300*time.Millisecond)

			// Publish a brand-new valid value on Node B and wait for Node A's watcher to apply it.
			newProps := buildMQTT5PublishProps(tc.newExpiry, tc.newCT, "", nil, nil, nil, 0)
			pubB, prB := wireConnectMQTT5(t, nodeB.mqttPort, "race-new-pub")
			wirePublishMQTT5(t, pubB, prB, topic, 1, true, 2, newProps, []byte(tc.newPayload))

			require.Eventually(t, func() bool {
				e, err := kv.Get(cluster.EncodeRetainedKey(topic))
				return err == nil && e.Revision() > entry.Revision() &&
					nodeA.conn.RetainedAppliedRevForTest(topic) >= e.Revision()
			}, 5*time.Second, 10*time.Millisecond)

			// Allow at least one comqtt 1s expiry tick to confirm the fresh value is untouched.
			time.Sleep(1100 * time.Millisecond)

			subNew, rNew := wireConnectMQTT5(t, nodeA.mqttPort, "race-sub-fresh")
			wireSubscribeMQTT5(t, subNew, rNew, topic, 0)
			got := wireReadMQTT5Publish(t, rNew)
			require.Equal(t, byte(1), got.header&1)
			require.Equal(t, tc.newPayload, string(got.payload))
			require.Equal(t, tc.newCT, got.contentType)
			if tc.newExpiry > 0 {
				require.True(t, got.hasMsgExpiry && got.msgExpiry > 0 && got.msgExpiry <= tc.newExpiry)
			} else {
				require.False(t, got.hasMsgExpiry)
			}
		})
	}
}
