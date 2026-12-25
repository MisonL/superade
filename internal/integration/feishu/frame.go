// Package feishu 是飞书开放平台的入站适配组件（MISON-35 / M3-E）。
//
// 内容：事件订阅「出站长连接」的 WS 客户端（含帧封套、分片重组、心跳、
// 断线指数退避重连）、少量只读 REST 调用（连通性自检用），以及事件规范化。
// 本包不接触数据库：收到的事件经注入的回调交给 service 层，按入站三要件
// （去重 / allowlist / 身份映射）处理——不为飞书旁路管道。
//
// 协议口径来源：飞书开放平台「使用长连接接收事件」文档与官方开源 Go SDK
// （github.com/larksuite/oapi-sdk-go v3 ws 包，MIT 许可）的帧模型——属 ADR-013
// 的生态对接（对接飞书本身），与被参照产品无关。这里按该公开帧格式自研封套
// 而非整包引入 SDK：SDK 的事件分发面覆盖其全部业务模型，而本集成只需要传输层；
// 自研封套让假服务端契约测试可以完全离线钉死线上格式（见 client_test.go），
// 不引入 gogo/protobuf 依赖。帧号与语义已与官方 SDK 生成代码（pbbp2.pb.go）及
// 两个独立第三方客户端实现交叉核对。许可证审查结论记录在对应 PR。
package feishu

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// 帧封套字段号（与飞书 pbbp2.proto 对齐，proto2 required/optional）。
const (
	tagSeqID           = 1<<3 | 0 // varint, required
	tagLogID           = 2<<3 | 0 // varint, required
	tagService         = 3<<3 | 0 // varint, required
	tagMethod          = 4<<3 | 0 // varint, required
	tagHeaders         = 5<<3 | 2 // message, repeated
	tagPayloadEncoding = 6<<3 | 2 // string, optional
	tagPayloadType     = 7<<3 | 2 // string, optional
	tagPayload         = 8<<3 | 2 // bytes, optional
	tagLogIDNew        = 9<<3 | 2 // string, optional

	tagHeaderKey   = 1<<3 | 2 // string, required
	tagHeaderValue = 2<<3 | 2 // string, required
)

const (
	methodControl int32 = 0 // 心跳等控制帧（ping/pong）
	methodData    int32 = 1 // 业务数据帧（event/card）
)

// 帧头键名与消息类型（协议枚举，非本项目自造）。
const (
	hdrType      = "type"
	hdrMessageID = "message_id"
	hdrSum       = "sum"
	hdrSeq       = "seq"
	hdrTraceID   = "trace_id"
	hdrBizRT     = "biz_rt"

	msgTypeEvent = "event"
	msgTypeCard  = "card"
	msgTypePing  = "ping"
	msgTypePong  = "pong"
)

// ErrBadFrame 表示收到的二进制帧不符合封套格式（宽容未知字段、严格线型）。
var ErrBadFrame = errors.New("feishu: malformed ws frame")

// Header 是帧的键值元数据。
type Header struct {
	Key   string
	Value string
}

// Frame 是一条 WS 二进制帧的封套投影。只保留本项目用到的字段；
// 未知字段解码时跳过、重编码（ACK）时不保留——服务端只回读封套标识与头。
type Frame struct {
	SeqID   uint64
	LogID   uint64
	Service int32
	Method  int32
	Headers []Header
	Payload []byte
}

// typeOf 返回帧的 type 头（无则空串）。
func (f *Frame) typeOf() string { return f.header(hdrType) }

func (f *Frame) header(key string) string {
	for _, h := range f.Headers {
		if h.Key == key {
			return h.Value
		}
	}
	return ""
}

func (f *Frame) addHeader(key, value string) {
	f.Headers = append(f.Headers, Header{Key: key, Value: value})
}

// controlFrame 构造控制帧（type=ping）。SeqID 由连接维护单调递增。
func controlFrame(seq uint64, service int32, typ string) Frame {
	f := Frame{SeqID: seq, Service: service, Method: methodControl}
	f.addHeader(hdrType, typ)
	return f
}

// ackPayload 是事件帧的 ACK 载荷（协议固定响应体；data 空数组，SDK 同形）。
var ackPayload = ackPayloadFor(200)

// ackPayloadFor 生成指定响应码的 ACK 体：200=已消费；500=处理失败请求重投。
func ackPayloadFor(code int) []byte {
	return []byte(fmt.Sprintf(`{"code":%d,"headers":{},"data":[]}`, code))
}

// Marshal 序列化帧为 protobuf 线格式。required 标量恒写出（含零值）。
func (f *Frame) Marshal() []byte {
	var b []byte
	b = appendVarintField(b, tagSeqID, f.SeqID)
	b = appendVarintField(b, tagLogID, f.LogID)
	b = appendVarintField(b, tagService, uint64(f.Service))
	b = appendVarintField(b, tagMethod, uint64(f.Method))
	for _, h := range f.Headers {
		var hb []byte
		hb = appendBytesField(hb, tagHeaderKey, []byte(h.Key))
		hb = appendBytesField(hb, tagHeaderValue, []byte(h.Value))
		b = appendBytesField(b, tagHeaders, hb)
	}
	if f.Payload != nil {
		b = appendBytesField(b, tagPayload, f.Payload)
	}
	return b
}

// UnmarshalFrame 解析帧。未知字段按线型跳过（协议加字段不炸老客户端）。
func UnmarshalFrame(data []byte) (Frame, error) {
	var f Frame
	for len(data) > 0 {
		tag, n := binary.Uvarint(data)
		if n <= 0 {
			return f, ErrBadFrame
		}
		data = data[n:]
		switch tag {
		case tagSeqID, tagLogID, tagService, tagMethod:
			v, n := binary.Uvarint(data)
			if n <= 0 {
				return f, ErrBadFrame
			}
			data = data[n:]
			switch tag {
			case tagSeqID:
				f.SeqID = v
			case tagLogID:
				f.LogID = v
			case tagService:
				f.Service = int32(v)
			case tagMethod:
				f.Method = int32(v)
			}
		case tagHeaders, tagPayloadEncoding, tagPayloadType, tagPayload, tagLogIDNew:
			v, n := binary.Uvarint(data)
			if n <= 0 || uint64(len(data)-n) < v {
				return f, ErrBadFrame
			}
			seg := data[n : n+int(v)]
			data = data[n+int(v):]
			switch tag {
			case tagHeaders:
				h, err := decodeHeader(seg)
				if err != nil {
					return f, err
				}
				f.Headers = append(f.Headers, h)
			case tagPayload:
				f.Payload = append([]byte(nil), seg...)
			}
		default:
			switch tag & 7 {
			case 0: // varint
				_, n := binary.Uvarint(data)
				if n <= 0 {
					return f, ErrBadFrame
				}
				data = data[n:]
			case 1: // fixed64
				if len(data) < 8 {
					return f, ErrBadFrame
				}
				data = data[8:]
			case 2: // length-delimited
				v, n := binary.Uvarint(data)
				if n <= 0 || uint64(len(data)-n) < v {
					return f, ErrBadFrame
				}
				data = data[n+int(v):]
			case 5: // fixed32
				if len(data) < 4 {
					return f, ErrBadFrame
				}
				data = data[4:]
			default:
				return f, fmt.Errorf("%w: wire type %d", ErrBadFrame, tag&7)
			}
		}
	}
	return f, nil
}

func decodeHeader(seg []byte) (Header, error) {
	var h Header
	for len(seg) > 0 {
		tag, n := binary.Uvarint(seg)
		if n <= 0 {
			return h, ErrBadFrame
		}
		seg = seg[n:]
		if tag&7 != 2 {
			return h, fmt.Errorf("%w: header field wire type %d", ErrBadFrame, tag&7)
		}
		v, n := binary.Uvarint(seg)
		if n <= 0 || uint64(len(seg)-n) < v {
			return h, ErrBadFrame
		}
		val := string(seg[n : n+int(v)])
		seg = seg[n+int(v):]
		switch tag {
		case tagHeaderKey:
			h.Key = val
		case tagHeaderValue:
			h.Value = val
		}
	}
	return h, nil
}

func appendVarintField(b []byte, tag uint64, v uint64) []byte {
	b = binary.AppendUvarint(b, tag)
	return binary.AppendUvarint(b, v)
}

func appendBytesField(b []byte, tag uint64, payload []byte) []byte {
	b = binary.AppendUvarint(b, tag)
	b = binary.AppendUvarint(b, uint64(len(payload)))
	return append(b, payload...)
}
