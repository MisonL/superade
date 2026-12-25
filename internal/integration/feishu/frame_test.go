package feishu

import (
	"bytes"
	"encoding/binary"
	"testing"
)

// TestFrameGoldenWire 用手工算好的 protobuf 线节钉死封套格式（帧号/线型写错
// 就是对接飞书的第一号事故，golden 断言比 round-trip 更硬）。
//
// 编码内容：SeqID=300（varint 0xAC 0x02）、LogID=7、Service=4160001、Method=1、
// Headers=[{type,event}]、Payload={"c":1}。
func TestFrameGoldenWire(t *testing.T) {
	f := Frame{
		SeqID:   300,
		LogID:   7,
		Service: 4160001,
		Method:  1,
		Headers: []Header{{Key: "type", Value: "event"}},
		Payload: []byte(`{"c":1}`),
	}
	seqID := binary.AppendUvarint(nil, 300)
	logID := binary.AppendUvarint(nil, 7)
	service := binary.AppendUvarint(nil, 4160001)
	method := binary.AppendUvarint(nil, 1)
	hdrBody := append(
		append([]byte{0x0A, byte(len("type"))}, "type"...),
		0x12, byte(len("event")))
	hdrBody = append(hdrBody, "event"...)

	want := []byte{0x08}
	want = append(want, seqID...)
	want = append(want, 0x10)
	want = append(want, logID...)
	want = append(want, 0x18)
	want = append(want, service...)
	want = append(want, 0x20)
	want = append(want, method...)
	want = append(want, 0x2A, byte(len(hdrBody)))
	want = append(want, hdrBody...)
	want = append(want, 0x42, byte(len(`{"c":1}`)))
	want = append(want, []byte(`{"c":1}`)...)

	got := f.Marshal()
	if !bytes.Equal(got, want) {
		t.Fatalf("Marshal() = % X, want % X", got, want)
	}
	back, err := UnmarshalFrame(got)
	if err != nil {
		t.Fatal(err)
	}
	if back.SeqID != f.SeqID || back.LogID != f.LogID || back.Service != f.Service ||
		back.Method != f.Method || len(back.Headers) != 1 ||
		back.Headers[0] != (Header{Key: "type", Value: "event"}) ||
		!bytes.Equal(back.Payload, f.Payload) {
		t.Fatalf("round-trip mismatch: %+v", back)
	}
}

func TestFrameEmptyRoundTrip(t *testing.T) {
	f := Frame{}
	back, err := UnmarshalFrame(f.Marshal())
	if err != nil {
		t.Fatal(err)
	}
	if back.SeqID != 0 || back.Method != 0 || back.Payload != nil {
		t.Fatalf("empty frame round-trip = %+v", back)
	}
}

// TestFrameUnknownFieldsTolerated 钉「协议加字段不炸老客户端」：未知的
// payload_encoding(6)/payload_type(7)/LogIDNew(9) 与自造字段（10 varint、11 bytes、12 fixed64）都要跳过。
func TestFrameUnknownFieldsTolerated(t *testing.T) {
	f := Frame{SeqID: 1, LogID: 2, Service: 3, Method: 1,
		Headers: []Header{{Key: "sum", Value: "1"}}}
	b := f.Marshal()
	b = appendBytesField(b, 6<<3|2, []byte("raw"))
	b = appendBytesField(b, 7<<3|2, []byte("application/json"))
	b = appendBytesField(b, 9<<3|2, []byte("log-new"))
	b = append(b, 10<<3|0)
	b = binary.AppendUvarint(b, 99)
	b = appendBytesField(b, 11<<3|2, []byte("future"))
	b = append(b, 12<<3|1)
	b = append(b, 0, 0, 0, 0, 0, 0, 0, 0)

	back, err := UnmarshalFrame(b)
	if err != nil {
		t.Fatalf("tolerate unknown fields: %v", err)
	}
	if back.SeqID != 1 || back.Method != 1 || len(back.Headers) != 1 || headers(back.Headers).str("sum") != "1" {
		t.Fatalf("decoded = %+v", back)
	}
}

func TestFrameMalformedRejected(t *testing.T) {
	for _, bad := range [][]byte{
		{0x08},             // varint 截断
		{0x2A, 0x05, 0x01}, // length 超界
		{0x2A, 0xFF, 0xFF}, // 非法长度头
		{0x08, 0x80},       // 悬挂 continuation 位
		{0x0B},             // 未定义线型 3
		{0x2A, 0x02, 0x0A}, // header 子消息截断
	} {
		if _, err := UnmarshalFrame(bad); err == nil {
			t.Errorf("malformed % X accepted", bad)
		}
	}
}

func TestControlAndAck(t *testing.T) {
	p := controlFrame(9, 42, msgTypePing)
	if p.Method != methodControl || p.Service != 42 || p.typeOf() != msgTypePing {
		t.Fatalf("control frame = %+v", p)
	}
	data := Frame{SeqID: 3, Service: 42, Method: methodData,
		Headers: []Header{{Key: "type", Value: "event"}}}
	ack := data
	ack.Payload = ackPayload
	ack.Headers = append(append([]Header(nil), data.Headers...), Header{Key: hdrBizRT, Value: "0"})
	back, err := UnmarshalFrame(ack.Marshal())
	if err != nil {
		t.Fatal(err)
	}
	hs := headers(back.Headers)
	if hs.str(hdrBizRT) != "0" || hs.str("type") != "event" || !bytes.Equal(back.Payload, ackPayload) ||
		back.SeqID != 3 || back.Service != 42 || back.Method != methodData {
		t.Fatalf("ack frame = %+v", back)
	}
}
