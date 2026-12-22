package p2p

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
	"time"

	gogotypes "github.com/cosmos/gogoproto/types"

	p2pproto "github.com/dashpay/tenderdash/proto/tendermint/p2p"
)

const (
	// appendGrowth bounds the bytes append allocates while a slice grows one
	// element at a time, relative to its final contents. Large slices grow by a
	// quarter, so all backing arrays together reach at most 6.25 times that.
	appendGrowth = 7
	// minAllocBytes is the smallest block charged for a non-empty allocation;
	// the runtime packs smaller pointer-free values into blocks of this size.
	minAllocBytes = 16
	// maxSmallAllocBytes is the largest allocation served from a size class;
	// larger ones are rounded up to whole pages.
	maxSmallAllocBytes = 32 << 10
	allocPageBytes     = 8 << 10
	// envelopeDecodeBase covers the envelope itself and its attribute map copy.
	envelopeDecodeBase = 512
	// attributeEntryBytes bounds the map memory of one decoded map entry,
	// including the map itself and the tables it outgrew.
	attributeEntryBytes = 384
	// maxLayoutFieldNumber bounds the size of a message's field table.
	maxLayoutFieldNumber = 1 << 10
	// Range of a protobuf Timestamp: years 1 to 9999.
	minTimestampSeconds = -62135596800
	maxTimestampSeconds = 253402300800
)

var errMalformedEnvelope = errors.New("malformed envelope encoding")

// allocClasses holds the allocation size for every request of up to
// maxSmallAllocBytes, by 8-byte step, as reported by the running Go runtime.
var allocClasses = func() (classes [maxSmallAllocBytes/8 + 1]int64) {
	for next := 1; next < len(classes); {
		size := cap(append([]byte(nil), make([]byte, next*8)...))
		for ; next <= size/8 && next < len(classes); next++ {
			classes[next] = max(int64(size), minAllocBytes)
		}
	}
	return classes
}()

// allocBytes returns the memory taken by an allocation of n bytes.
func allocBytes(n int) int64 {
	if n <= maxSmallAllocBytes {
		return allocClasses[(n+7)/8]
	}
	return (int64(n) + allocPageBytes - 1) &^ (allocPageBytes - 1)
}

// structBytes returns the memory taken by a heap-allocated struct of type t.
func structBytes(t reflect.Type) int64 {
	n := int(t.Size())
	if n > 512 {
		n += 8 // the runtime prefixes larger objects that hold pointers with a header
	}
	return allocBytes(n)
}

type fieldKind uint8

const (
	fieldUnknown fieldKind = iota // not in the schema; the decoder skips it
	fieldScalar
	fieldBytes
	fieldString
	fieldMessage
	fieldStdTime // a time.Time or time.Duration
	fieldStringMap
)

// fieldLayout describes what decoding one occurrence of a field allocates.
type fieldLayout struct {
	kind     fieldKind
	wire     uint64 // wire type of a scalar
	duration bool   // a fieldStdTime holds a time.Duration
	repeated bool
	merges   bool           // a later occurrence decodes into the value of an earlier one
	cost     int64          // fixed bytes per occurrence, or per element of a packed field
	message  *messageLayout // for fieldMessage
}

var unknownField fieldLayout

// messageLayout lists the fields of a message by field number.
type messageLayout struct {
	fields []fieldLayout
}

// envelopeLayout is derived from the generated Go types, so it follows the
// schema of every message an Envelope can carry. It assumes that each of them
// is decoded by its gogoproto-generated Unmarshal; a hand-written one is not
// detected and needs its own cost model.
var envelopeLayout = func() *messageLayout {
	layout, err := newMessageLayout(reflect.TypeOf(p2pproto.Envelope{}), map[reflect.Type]*messageLayout{})
	if err != nil {
		panic(fmt.Sprintf("p2p envelope layout: %v", err))
	}
	return layout
}()

// newMessageLayout derives the layout of a generated message struct. It fails on
// constructs whose decoding cost is not modeled. Rejecting recursive messages
// bounds the depth of messageLayout.cost by the schema.
func newMessageLayout(t reflect.Type, known map[reflect.Type]*messageLayout) (*messageLayout, error) {
	if layout, ok := known[t]; ok {
		if layout == nil {
			return nil, fmt.Errorf("%v: recursive messages are not supported", t)
		}
		return layout, nil
	}
	known[t] = nil
	layout := &messageLayout{}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if f.Tag.Get("protobuf_oneof") != "" {
			continue // its members are listed by XXX_OneofWrappers
		}
		if err := layout.add(f, 0, true, known); err != nil {
			return nil, fmt.Errorf("%v.%s: %w", t, f.Name, err)
		}
	}
	if m, ok := reflect.New(t).Interface().(interface{ XXX_OneofWrappers() []interface{} }); ok {
		for _, w := range m.XXX_OneofWrappers() {
			wrapper := reflect.TypeOf(w).Elem()
			if err := layout.add(wrapper.Field(0), structBytes(wrapper), false, known); err != nil {
				return nil, fmt.Errorf("%v: %w", wrapper, err)
			}
		}
	}
	known[t] = layout
	return layout, nil
}

// add derives the layout of a struct field. cost is the fixed cost of an
// occurrence in addition to that of the field's own type.
func (m *messageLayout) add(f reflect.StructField, cost int64, merges bool, known map[reflect.Type]*messageLayout) error {
	// Tag format: wire type, field number, label, then options.
	tag := strings.Split(f.Tag.Get("protobuf"), ",")
	if len(tag) < 3 {
		return errors.New("not a protobuf field")
	}
	number, err := strconv.Atoi(tag[1])
	if err != nil || number <= 0 || number > maxLayoutFieldNumber {
		return fmt.Errorf("unsupported field number %q", tag[1])
	}
	field := fieldLayout{cost: cost, repeated: tag[2] == "rep", merges: merges}
	stdTime := false
	for _, option := range tag[3:] {
		switch {
		case option == "stdtime" || option == "stdduration":
			stdTime = true
		case option == "wktptr" || strings.HasPrefix(option, "customtype="):
			return fmt.Errorf("unsupported option %q", option)
		}
	}

	t := f.Type
	if field.repeated && t.Kind() != reflect.Map {
		if t.Kind() != reflect.Slice {
			return fmt.Errorf("unsupported repeated type %v", t)
		}
		t = t.Elem()
		field.merges = false
		field.cost += max(int64(appendGrowth*int(t.Size())), minAllocBytes)
	}
	pointer := t.Kind() == reflect.Pointer
	if pointer {
		t = t.Elem()
		field.cost += structBytes(t)
	}

	switch kind := t.Kind(); {
	case stdTime:
		field.kind = fieldStdTime
		field.duration = t == reflect.TypeOf(time.Duration(0))
		field.cost += structBytes(reflect.TypeOf(gogotypes.Timestamp{})) + minAllocBytes
	case kind == reflect.Struct && tag[0] == "bytes":
		field.kind = fieldMessage
		if field.message, err = newMessageLayout(t, known); err != nil {
			return err
		}
	case pointer:
		return fmt.Errorf("unsupported type %v", f.Type)
	case kind == reflect.Map && t.Key().Kind() == reflect.String && t.Elem().Kind() == reflect.String:
		field.kind = fieldStringMap
		field.cost += attributeEntryBytes
	case kind == reflect.String && tag[0] == "bytes":
		field.kind = fieldString
	case kind == reflect.Slice && t.Elem().Kind() == reflect.Uint8 && tag[0] == "bytes":
		field.kind = fieldBytes
	case kind == reflect.Bool || kind >= reflect.Int32 && kind <= reflect.Float64:
		field.kind = fieldScalar
		switch tag[0] {
		case "varint", "zigzag32", "zigzag64":
			field.wire = 0
		case "fixed64":
			field.wire = 1
		case "fixed32":
			field.wire = 5
		default:
			return fmt.Errorf("unsupported scalar encoding %q", tag[0])
		}
	default:
		return fmt.Errorf("unsupported type %v", f.Type)
	}

	for len(m.fields) <= number {
		m.fields = append(m.fields, fieldLayout{})
	}
	m.fields[number] = field
	return nil
}

// envelopeDecodeCost estimates, from above, the bytes allocated to decode an
// encoded p2p Envelope and convert it into its domain type, without decoding
// it. It returns false, and no estimate, when the decoder would reject bz.
func envelopeDecodeCost(bz []byte) (int64, bool) {
	cost, ok := envelopeLayout.cost(bz, false)
	return envelopeDecodeBase + cost, ok
}

// cost walks the encoding b of one message the way the generated decoder does
// and sums what the decoder allocates for its fields. merged tells that the
// message decodes into an existing value. It is linear in len(b) and does not
// allocate.
func (m *messageLayout) cost(b []byte, merged bool) (total int64, ok bool) {
	var seen uint64 // field numbers already present, up to 63
	for i := 0; i < len(b); {
		tag, next := readUvarint(b, i)
		number, wire := fieldNumber(tag), tag&7
		if next < 0 || wire == 4 || number <= 0 {
			return total, false
		}
		f := &unknownField
		if int(number) < len(m.fields) {
			f = &m.fields[number]
		}
		if f.kind == fieldUnknown {
			if i = skipField(b, i); i < 0 {
				return total, false
			}
			continue
		}
		if f.kind == fieldScalar && wire == f.wire {
			if i = skipScalar(b, next, wire); i < 0 {
				return total, false
			}
			total += f.cost
			continue
		}
		if wire != 2 || f.kind == fieldScalar && !f.repeated {
			return total, false
		}
		start, end := readLength(b, next)
		if end < 0 {
			return total, false
		}
		if f.kind == fieldScalar { // packed
			for i = start; i < end; {
				if i = skipScalar(b, i, f.wire); i < 0 {
					return total, false
				}
				total += f.cost
			}
			continue
		}

		bit := uint64(0)
		if number < 64 {
			bit = 1 << uint(number)
		}
		again := f.merges && (merged || bit == 0 || seen&bit != 0)
		seen |= bit
		total += f.cost
		switch f.kind {
		case fieldBytes:
			n := end - start
			if again {
				n *= 2 // outgrowing the earlier buffer can double it
			}
			total += allocBytes(n)
		case fieldString:
			total += allocBytes(end - start)
		case fieldStdTime:
			if !validStdTime(b[start:end], f.duration) {
				return total, false
			}
			total += appendGrowth * int64(end-start) // unknown fields are kept
		case fieldMessage:
			nested, valid := f.message.cost(b[start:end], again)
			total += nested
			if !valid {
				return total, false
			}
		case fieldStringMap:
			entry, valid := stringMapEntryCost(b, start, end)
			total += entry
			if !valid {
				return total, false
			}
		}
		i = end
	}
	return total, true
}

// stringMapEntryCost sums the keys and values in the map entry b[i:end].
func stringMapEntryCost(b []byte, i, end int) (total int64, ok bool) {
	for i < end {
		tag, next := readUvarint(b, i)
		if next < 0 {
			return total, false
		}
		if number := fieldNumber(tag); number != 1 && number != 2 {
			if i = skipField(b, i); i < 0 || i > end {
				return total, false
			}
			continue
		}
		start, stop := readLength(b, next)
		if stop < 0 {
			return total, false
		}
		total += allocBytes(stop - start)
		i = stop
	}
	return total, true
}

// validStdTime reports whether b holds a valid time.Time or time.Duration.
func validStdTime(b []byte, duration bool) bool {
	var values [3]int64 // seconds and nanoseconds, by field number
	for i := 0; i < len(b); {
		tag, next := readUvarint(b, i)
		number := fieldNumber(tag)
		if next < 0 || number <= 0 {
			return false
		}
		if number >= int32(len(values)) {
			if i = skipField(b, i); i < 0 {
				return false
			}
			continue
		}
		value, end := readUvarint(b, next)
		if tag&7 != 0 || end < 0 {
			return false
		}
		values[number], i = int64(value), end //nolint:gosec // negative values wrap
	}
	seconds, nanos := values[1], int64(int32(values[2])) //nolint:gosec // truncated as by the decoder
	if !duration {
		return seconds >= minTimestampSeconds && seconds < maxTimestampSeconds && nanos >= 0 && nanos < 1e9
	}
	const maxSeconds = math.MaxInt64 / int64(time.Second)
	if seconds < -maxSeconds || seconds > maxSeconds || nanos <= -1e9 || nanos >= 1e9 {
		return false
	}
	// The parts must agree in sign, and so must their sum unless it overflows.
	return nanos == 0 || (seconds == 0 || seconds < 0 == (nanos < 0)) && seconds*1e9+nanos < 0 == (nanos < 0)
}

// fieldNumber returns the field number of a tag, truncated as the decoder does.
func fieldNumber(tag uint64) int32 {
	return int32(tag >> 3) //nolint:gosec // truncation intended
}

// countAttributes returns the number of attribute entries in a valid envelope.
func countAttributes(bz []byte) (n int) {
	for i := 0; i >= 0 && i < len(bz); i = skipField(bz, i) {
		if tag, _ := readUvarint(bz, i); fieldNumber(tag) == 1 {
			n++
		}
	}
	return n
}

// readUvarint decodes the varint at b[i:] and returns the offset after it, or a
// negative offset when it is truncated or too long.
func readUvarint(b []byte, i int) (uint64, int) {
	var v uint64
	for shift := uint(0); shift < 64 && i < len(b); shift += 7 {
		c := b[i]
		i++
		v |= uint64(c&0x7f) << shift
		if c < 0x80 {
			return v, i
		}
	}
	return 0, -1
}

// readLength decodes the length prefix at b[i:] and returns the bounds of the
// bytes it covers; end is negative when they do not lie within b.
func readLength(b []byte, i int) (start, end int) {
	n, start := readUvarint(b, i)
	if start < 0 || n > uint64(len(b[start:])) {
		return 0, -1
	}
	return start, start + int(n) //nolint:gosec // at most len(b)
}

// skipScalar returns the offset after the scalar of the given wire type at
// b[i:], or a negative offset when it is malformed.
func skipScalar(b []byte, i int, wire uint64) int {
	switch wire {
	case 0:
		_, i = readUvarint(b, i)
		return i
	case 1:
		i += 8
	case 5:
		i += 4
	}
	if i > len(b) {
		return -1
	}
	return i
}

// skipField returns the offset after the field, or the group of fields, whose
// tag is at b[i:], or a negative offset when it is malformed.
func skipField(b []byte, i int) int {
	for depth := 0; i < len(b); {
		tag, next := readUvarint(b, i)
		if next < 0 {
			return -1
		}
		i = next
		switch wire := tag & 7; wire {
		case 0, 1, 5:
			i = skipScalar(b, i, wire)
		case 2:
			_, i = readLength(b, i)
		case 3:
			depth++
		case 4:
			depth--
		default:
			return -1
		}
		if i < 0 || depth < 0 {
			return -1
		}
		if depth == 0 {
			return i
		}
	}
	return -1
}
