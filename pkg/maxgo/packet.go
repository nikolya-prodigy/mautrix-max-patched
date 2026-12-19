package maxgo

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"log"

	"github.com/vmihailenco/msgpack/v5"
)




func init() {
	// MAX encodes IDs and timestamps as MessagePack extension type 1 wrapping an int32/int64.
	msgpack.RegisterExt(1, (*MaxExtValue)(nil))
}

// MaxExtValue represents a MAX MessagePack extension type 1 integer (IDs and timestamps).
type MaxExtValue struct {
	Value int64
}

// NewMaxID wraps an int64 identifier or timestamp as a MaxExtValue.
func NewMaxID(id int64) *MaxExtValue {
	return &MaxExtValue{Value: id}
}

// MarshalMsgpack encodes Value as MessagePack int32 when it fits in 32 bits, otherwise int64.
func (v *MaxExtValue) MarshalMsgpack() ([]byte, error) {
	if v.Value >= -2147483648 && v.Value <= 2147483647 {
		return msgpack.Marshal(int32(v.Value))
	}
	return msgpack.Marshal(v.Value)
}

// UnmarshalMsgpack decodes a MessagePack-encoded or raw big-endian integer from extension bytes.
func (v *MaxExtValue) UnmarshalMsgpack(b []byte) error {
	if len(b) == 0 {
		v.Value = 0
		return nil
	}
	var raw int64
	dec := msgpack.NewDecoder(bytes.NewReader(b))
	if err := dec.Decode(&raw); err == nil {
		v.Value = raw
		return nil
	}
	switch len(b) {
	case 8:
		v.Value = int64(binary.BigEndian.Uint64(b))
	case 4:
		v.Value = int64(int32(binary.BigEndian.Uint32(b)))
	case 2:
		v.Value = int64(int16(binary.BigEndian.Uint16(b)))
	case 1:
		v.Value = int64(int8(b[0]))
	default:
		v.Value = 0
	}
	return nil
}

// Wire framing constants for the MAX binary protocol.
const (
	HeaderSize   = 10
	ProtoVersion = 10
)

// Packet represents a decoded MAX binary WebSocket frame.
type Packet struct {
	Version uint8
	Cmd     uint8
	Seq     int16
	Opcode  int16
	Flags   uint8
	Len     uint32
	Payload interface{}
}

// EncodePacket packs a 10-byte MAX header and MessagePack payload into a binary frame.
func EncodePacket(cmd uint8, seq int16, opcode int16, payload interface{}) ([]byte, error) {
	var payloadBytes []byte
	var err error

	if payload != nil {
		payloadBytes, err = msgpack.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal payload with msgpack: %w", err)
		}
	}

	payloadLen := uint32(len(payloadBytes))
	packet := make([]byte, HeaderSize+payloadLen)

	packet[0] = ProtoVersion
	packet[1] = cmd
	binary.BigEndian.PutUint16(packet[2:4], uint16(seq))
	binary.BigEndian.PutUint16(packet[4:6], uint16(opcode))
	packet[6] = 0 // Outgoing frames are sent uncompressed.

	// 24-bit big-endian payload length.
	packet[7] = byte((payloadLen >> 16) & 0xFF)
	packet[8] = byte((payloadLen >> 8) & 0xFF)
	packet[9] = byte(payloadLen & 0xFF)

	if payloadLen > 0 {
		copy(packet[HeaderSize:], payloadBytes)
	}

	return packet, nil
}

// DecodePacket parses a 10-byte MAX header and decodes the optional LZ4/MessagePack payload.
func DecodePacket(data []byte) (*Packet, error) {
	if len(data) < HeaderSize {
		return nil, fmt.Errorf("packet too short: got %d bytes, expected at least %d", len(data), HeaderSize)
	}

	version := data[0]
	cmd := data[1]
	seq := int16(binary.BigEndian.Uint16(data[2:4]))
	opcode := int16(binary.BigEndian.Uint16(data[4:6]))
	flags := data[6]

	payloadLen := (uint32(data[7]) << 16) | (uint32(data[8]) << 8) | uint32(data[9])

	pkt := &Packet{
		Version: version,
		Cmd:     cmd,
		Seq:     seq,
		Opcode:  opcode,
		Flags:   flags,
		Len:     payloadLen,
	}

	if payloadLen > 0 && len(data) >= HeaderSize+int(payloadLen) {
		payloadData := data[HeaderSize : HeaderSize+payloadLen]

		if flags > 0 {
			decompressedSize := int(payloadLen) * max(int(flags), 4)
			decompressed, err := DecompressLZ4(payloadData, decompressedSize)
			if err != nil {
				return pkt, fmt.Errorf("lz4 decompress error: %w", err)
			}
			payloadData = decompressed
		}

		dec := msgpack.NewDecoder(bytes.NewReader(payloadData))
		dec.SetCustomStructTag("msgpack")
		val, err := DecodeAnyMsgpack(dec)
		if err != nil {
			log.Printf("[MsgPack Decode Fail] Opcode=%d Cmd=%d Flags=%d payloadLen=%d err=%v", pkt.Opcode, pkt.Cmd, flags, len(payloadData), err)
			pkt.Payload = map[string]interface{}{"raw_bytes": payloadData, "error": err.Error()}
		} else {
			pkt.Payload = val
		}
	}

	return pkt, nil
}

// DecodeAnyMsgpack decodes arbitrary MessagePack values, normalizing map keys (including MaxExtValue) to strings.
func DecodeAnyMsgpack(dec *msgpack.Decoder) (interface{}, error) {
	code, err := dec.PeekCode()
	if err != nil {
		return nil, err
	}

	isMap := (code >= 0x80 && code <= 0x8f) || code == 0xde || code == 0xdf
	if isMap {
		mapLen, err := dec.DecodeMapLen()
		if err != nil {
			return nil, err
		}
		res := make(map[string]interface{}, mapLen)
		for i := 0; i < mapLen; i++ {
			k, err := DecodeAnyMsgpack(dec)
			if err != nil {
				return nil, err
			}
			v, err := DecodeAnyMsgpack(dec)
			if err != nil {
				return nil, err
			}
			res[convertKeyToString(k)] = v
		}
		return res, nil
	}

	isArray := (code >= 0x90 && code <= 0x9f) || code == 0xdc || code == 0xdd
	if isArray {
		arrLen, err := dec.DecodeArrayLen()
		if err != nil {
			return nil, err
		}
		res := make([]interface{}, arrLen)
		for i := 0; i < arrLen; i++ {
			v, err := DecodeAnyMsgpack(dec)
			if err != nil {
				return nil, err
			}
			res[i] = v
		}
		return res, nil
	}


	return dec.DecodeInterface()
}

func convertKeyToString(k interface{}) string {
	switch v := k.(type) {
	case string:
		return v
	case *MaxExtValue:
		if v != nil {
			return fmt.Sprintf("%d", v.Value)
		}
		return ""
	case int64:
		return fmt.Sprintf("%d", v)
	case int:
		return fmt.Sprintf("%d", v)
	case uint64:
		return fmt.Sprintf("%d", v)
	default:
		return fmt.Sprintf("%v", v)
	}
}


// NormalizeMsgpackVal recursively converts map[interface{}]interface{} values into map[string]interface{},
// formatting MaxExtValue and integer keys as strings.
func NormalizeMsgpackVal(val interface{}) interface{} {
	switch v := val.(type) {
	case map[interface{}]interface{}:
		m := make(map[string]interface{}, len(v))
		for k, item := range v {
			strKey := ""
			switch keyObj := k.(type) {
			case string:
				strKey = keyObj
			case *MaxExtValue:
				if keyObj != nil {
					strKey = fmt.Sprintf("%d", keyObj.Value)
				}
			case int64:
				strKey = fmt.Sprintf("%d", keyObj)
			case int:
				strKey = fmt.Sprintf("%d", keyObj)
			default:
				strKey = fmt.Sprintf("%v", keyObj)
			}
			m[strKey] = NormalizeMsgpackVal(item)
		}
		return m
	case map[string]interface{}:
		m := make(map[string]interface{}, len(v))
		for k, item := range v {
			m[k] = NormalizeMsgpackVal(item)
		}
		return m
	case []interface{}:
		slice := make([]interface{}, len(v))
		for i, item := range v {
			slice[i] = NormalizeMsgpackVal(item)
		}
		return slice
	default:
		return val
	}
}
