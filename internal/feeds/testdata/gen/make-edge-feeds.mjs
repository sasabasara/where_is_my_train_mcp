// Writes hand-encoded feeds that exercise what the saved MTA feeds do not:
// optional fields set explicitly to their default, enum numbers the schema does
// not know, unknown fields, empty sub-messages, extreme numbers, fields out of
// order, and messages that both decoders must reject.
//
// The bytes are written field by field with protobufjs's Writer primitives, not
// with a message encoder, so the fixtures do not depend on either decoder's
// idea of the schema. dump-feeds.mjs then records how protobufjs reads them.
//
//   edge/*.pb.gz       must decode; the dumps must match the Go decoder
//   rejected/*.pb.gz   must fail to decode in both
//   divergent/*.pb.gz  decode in both, with different results (documented in
//                      parity_test.go); no real encoder produces these
//
// Run from the repository root, before dump-feeds.mjs:
//   node internal/feeds/testdata/gen/make-edge-feeds.mjs
import protobuf from 'protobufjs';
import { mkdirSync, writeFileSync } from 'node:fs';
import { gzipSync } from 'node:zlib';

const { Writer } = protobuf;
const VARINT = 0, FIXED64 = 1, BYTES = 2, START_GROUP = 3, END_GROUP = 4, FIXED32 = 5;

// One message: fields are written in the order the calls are made.
class Msg {
  constructor() { this.w = Writer.create(); }
  tag(field, type) { this.w.uint32(((field << 3) | type) >>> 0); return this; }
  uint(field, n) { this.tag(field, VARINT).w.uint32(n); return this; }
  int(field, n) { this.tag(field, VARINT).w.int32(n); return this; }
  uint64(field, n) { this.tag(field, VARINT).w.uint64(n); return this; }
  int64(field, n) { this.tag(field, VARINT).w.int64(n); return this; }
  bool(field, b) { return this.uint(field, b ? 1 : 0); }
  str(field, s) { this.tag(field, BYTES).w.string(s); return this; }
  float(field, x) { this.tag(field, FIXED32).w.float(x); return this; }
  double(field, x) { this.tag(field, FIXED64).w.double(x); return this; }
  msg(field, m) { this.tag(field, BYTES).w.bytes(m.bytes()); return this; }
  raw(bytes) { for (const b of bytes) this.w.int32(b & 0x7f); return this; } // single bytes < 0x80
  bytes() { return this.w.finish(); }
}
const m = () => new Msg();

const header = () => m().str(1, '2.0').uint64(3, 1798310327);
const feed = (...entities) => entities.reduce((f, e) => f.msg(2, e), m().msg(1, header()));
const text = (s, language) => {
  const translation = m().str(1, s);
  if (language) translation.str(2, language);
  return m().msg(1, translation);
};

const tricky = 'é😀 "quoted" back\\slash \n\t\r\b\f \u0001\u001f\u007f \u2028\u2029 </script> &';

const edge = {
  // Every optional field present on the wire with its default (or zero) value.
  // protobufjs reports them (they are own properties); in Go the pointers are
  // non-nil. An unset field elsewhere in this file must stay absent.
  'explicit-defaults': m()
    .msg(1, m().str(1, '2.0').uint(2, 0).uint64(3, 0).str(4, '')
      .msg(1001, m().str(1, '1.0')
        .msg(2, m().str(1, '1').msg(2, m().uint64(1, 0).uint64(2, '18446744073709551615')))
        .msg(2, m())))
    .msg(2, m().str(1, 'defaults').bool(2, false)
      .msg(3, m()
        .msg(1, m().str(1, 'T1').str(2, '').str(3, '').uint(4, 0).str(5, '').uint(6, 0)
          .msg(1001, m().str(1, '').bool(2, false).uint(3, 1)))
        .msg(2, m().uint(1, 0).msg(2, m()).msg(3, m().int(1, -30).int64(2, -5).int(3, 0).int64(4, 0))
          .str(4, '').uint(5, 0).msg(6, m().str(1, '').uint(3, 0)).uint(7, 0).msg(1001, m()))
        .msg(2, m().msg(2, m().int64(2, 1798310336)).str(4, '635N'))
        .msg(3, m().str(1, '').uint(4, 0))
        .uint64(4, 0).int(5, 0)
        .msg(6, m().str(1, ''))))
    .msg(2, m().str(1, 'unset')
      .msg(3, m().msg(1, m()).msg(2, m())))
    .bytes(),

  // Enum numbers that the schema does not define: protobufjs keeps the number.
  'unknown-enums': feed(
    m().str(1, 'trip')
      .msg(3, m()
        .msg(1, m().str(1, 'T2').uint(4, 99).msg(1001, m().uint(3, 9)))
        .msg(2, m().str(4, 'A').uint(5, 42).uint(7, 77))
        .msg(2, m().str(4, 'B').uint(5, 1))
        .msg(2, m().str(4, 'C').uint(5, 2))),
    m().str(1, 'vehicle')
      .msg(4, m().uint(4, 9).uint(6, 50).uint(9, 60).msg(8, m().uint(4, 12))),
    m().str(1, 'alert')
      .msg(5, m().uint(6, 100).uint(7, 101).uint(14, 102)),
    m().str(1, 'negative').msg(3, m().msg(1, m().str(1, 'T3').int(4, -1)))
  ).bytes(),

  // Numbers at the edges of their types, and every vehicle field.
  'numbers': feed(
    m().str(1, 'vehicle')
      .msg(4, m()
        .msg(1, m().str(1, 'T3').str(2, '25:10:00').str(3, '20261226').str(5, '6X').uint(6, 4294967295))
        .msg(2, m().float(1, 40.7128).float(2, -74.006).float(3, 0).double(4, 12345.678).float(5, 13.5))
        .uint(3, 4294967295).uint(4, 2).uint64(5, '18446744073709551615').uint(6, 0)
        .str(7, '635N').msg(8, m().str(1, 'v').str(2, 'L').str(3, '').uint(4, 0))
        .uint(9, 7).uint(10, 0)
        .msg(11, m().str(1, 'c1').str(2, 'car').uint(3, 7).int(4, -1).uint(5, 1))
        .msg(11, m())),
    m().str(1, 'times')
      .msg(3, m().msg(1, m().str(1, 'T4'))
        .msg(2, m().msg(2, m().int64(2, '9223372036854775807').int(1, 2147483647))
          .msg(3, m().int64(2, '-9223372036854775808').int(1, -2147483648)))
        .uint64(4, '9007199254740993').int(5, -1)),
    m().str(1, 'floats')
      .msg(4, m().msg(2, m().float(1, 0.1).float(2, -0).float(3, 1e-7).double(4, 1e21).float(5, 3.4028234663852886e38)))
  ).bytes(),

  // Unknown fields of every wire type, in several messages. Both skip them.
  'unknown-fields': feed(
    m().uint(99, 7).str(1, 'unknown').str(100, 'ignored').tag(101, FIXED32).raw([1, 2, 3, 4])
      .tag(102, FIXED64).raw([1, 2, 3, 4, 5, 6, 7, 8])
      .tag(103, START_GROUP).uint(1, 5).str(2, 'in group').tag(103, END_GROUP)
      .msg(3, m().uint(200, 1).msg(1, m().str(1, 'T5').str(300, 'x')).msg(2, m().str(4, 'S').uint(400, 3)))
  ).bytes(),

  // Fields in descending order on the wire: the object keys still come out in
  // schema order, and repeated fields keep wire order.
  'field-order': m()
    .msg(2, m()
      .msg(3, m().int(5, 60).uint64(4, 5)
        .msg(2, m().msg(1001, m().str(2, 'B2').str(1, 'A1')).uint(5, 1).str(4, 'second').msg(3, m().int64(2, 2)).msg(2, m().int64(2, 1)).uint(1, 9))
        .msg(2, m().str(4, 'first'))
        .msg(1, m().msg(1001, m().uint(3, 3).str(1, '0A')).str(5, 'A').str(3, '20261226').str(2, '01:02:03').str(1, 'T6')))
      .bool(2, true).str(1, 'reversed'))
    .msg(2, m().str(1, 'second entity'))
    .msg(1, m().msg(1001, m().str(1, '1.0')).uint64(3, 1798310327).str(1, '2.0'))
    .bytes(),

  // An alert with every field the alerts feed uses, and the newer entity kinds.
  'alert-and-newer-kinds': feed(
    m().str(1, 'alert')
      .msg(5, m()
        .msg(1, m().uint64(1, 1).uint64(2, 2)).msg(1, m())
        .msg(5, m().str(1, 'MTASBWY').str(2, '6').int(3, -1).msg(4, m().str(1, 'T7')).str(5, '635').uint(6, 1))
        .uint(6, 3).uint(7, 2)
        .msg(8, text('https://example.invalid/a?b=c&d', 'en'))
        .msg(10, text(tricky, 'en'))
        .msg(11, m())
        .uint(14, 4)),
    m().str(1, 'shape').msg(6, m().str(1, 's').str(2, 'abc')),
    m().str(1, 'stop')
      .msg(7, m().str(1, 'st').msg(3, text('Name')).float(6, 40.5).float(7, -73.5).uint(13, 0)),
    m().str(1, 'modifications')
      .msg(8, m()
        .msg(1, m().str(1, 'a').str(1, 'b').str(2, 'x'))
        .str(2, '1').str(2, '2')
        .msg(4, m().msg(1, m().uint(1, 1)).msg(2, m().str(2, 'end')).int(3, 0)
          .msg(4, m().int(1, -1).str(2, 'r')).str(5, 'alert').uint64(6, 5)))
  ).bytes(),

  // Strings that need care when written as JSON, a repeated scalar, and a
  // non-canonical bool (any non-zero varint is true).
  'strings': feed(
    m().str(1, tricky).uint(2, 2)
      .msg(3, m().msg(1, m().str(1, 'first').str(1, tricky).str(5, '')))
  ).bytes(),

  // No entities at all: a valid, empty feed.
  'empty': m().msg(1, header()).bytes()
};

const complete = feed(m().str(1, 'e').msg(3, m().msg(1, m().str(1, 'T')))).bytes();
const rejected = {
  'no-bytes': new Uint8Array(0),
  'missing-header': m().msg(2, m().str(1, 'e')).bytes(),
  'missing-version': m().msg(1, m().uint64(3, 1798310327)).bytes(),
  'missing-entity-id': feed(m().bool(2, false)).bytes(),
  'missing-trip': feed(m().str(1, 'e').msg(3, m().uint64(4, 1))).bytes(),
  'missing-longitude': feed(m().str(1, 'e').msg(4, m().msg(2, m().float(1, 40.7)))).bytes(),
  'missing-translation-text': feed(m().str(1, 'e').msg(5, m().msg(10, m().msg(1, m().str(2, 'en'))))).bytes(),
  'missing-extension-required': m().msg(1, header().msg(1001, m())).bytes(),
  'truncated': complete.slice(0, complete.length - 3),
  'length-past-end': m().msg(1, header()).tag(2, BYTES).raw([100, 1, 2]).bytes(),
  'unterminated-group': feed(m().str(1, 'e').tag(103, START_GROUP).uint(1, 5)).bytes()
};

const divergent = {
  // A non-repeated message field sent twice. The protobuf rule is to merge the
  // two; protobufjs keeps only the last.
  'duplicate-message-field': feed(
    m().str(1, 'e').msg(3, m().msg(1, m().str(1, 'T8')).msg(1, m().str(5, 'A')))
  ).bytes(),
  // A known field sent with the wrong wire type (trip_id as a varint). Go
  // treats it as an unknown field; protobufjs reads it as the declared type.
  'wrong-wire-type': feed(
    m().str(1, 'e').msg(3, m().msg(1, m().uint(1, 0).str(5, 'A')))
  ).bytes()
};

const testdata = 'internal/feeds/testdata';
for (const [set, files] of Object.entries({ edge, rejected, divergent })) {
  mkdirSync(`${testdata}/${set}`, { recursive: true });
  for (const [name, bytes] of Object.entries(files)) {
    writeFileSync(`${testdata}/${set}/${name}.pb.gz`, gzipSync(bytes, { level: 9 }));
  }
  console.log(`${set}: ${Object.keys(files).length} files`);
}
