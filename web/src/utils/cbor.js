const textEncoder = new TextEncoder();
const textDecoder = new TextDecoder("utf-8", { fatal: true });

export const bytesToHex = (input) => {
  const bytes =
    input instanceof Uint8Array
      ? input
      : input instanceof ArrayBuffer
        ? new Uint8Array(input)
        : new Uint8Array(0);
  const parts = new Array(bytes.length);
  for (let i = 0; i < bytes.length; i += 1) {
    parts[i] = bytes[i].toString(16).padStart(2, "0");
  }
  return parts.join(" ");
};

const writeTypeAndLength = (out, major, value) => {
  const prefix = major << 5;
  if (typeof value === "bigint") {
    if (value < 24n) {
      out.push(prefix | Number(value));
    } else if (value <= 0xffn) {
      out.push(prefix | 24, Number(value));
    } else if (value <= 0xffffn) {
      const n = Number(value);
      out.push(prefix | 25, (n >> 8) & 0xff, n & 0xff);
    } else if (value <= 0xffffffffn) {
      const n = Number(value);
      out.push(
        prefix | 26,
        (n >>> 24) & 0xff,
        (n >>> 16) & 0xff,
        (n >>> 8) & 0xff,
        n & 0xff
      );
    } else {
      const buf = new ArrayBuffer(8);
      new DataView(buf).setBigUint64(0, value, false);
      out.push(prefix | 27, ...new Uint8Array(buf));
    }
    return;
  }

  if (value < 24) {
    out.push(prefix | value);
  } else if (value <= 0xff) {
    out.push(prefix | 24, value);
  } else if (value <= 0xffff) {
    out.push(prefix | 25, (value >> 8) & 0xff, value & 0xff);
  } else if (value <= 0xffffffff) {
    out.push(
      prefix | 26,
      (value >>> 24) & 0xff,
      (value >>> 16) & 0xff,
      (value >>> 8) & 0xff,
      value & 0xff
    );
  } else {
    const buf = new ArrayBuffer(8);
    new DataView(buf).setBigUint64(0, BigInt(value), false);
    out.push(prefix | 27, ...new Uint8Array(buf));
  }
};

const encodeValue = (out, value) => {
  if (value === null || value === undefined) {
    out.push(0xf6); // null
    return;
  }
  const type = typeof value;
  if (type === "boolean") {
    out.push(value ? 0xf5 : 0xf4);
    return;
  }
  if (type === "bigint") {
    if (value >= 0n) {
      writeTypeAndLength(out, 0, value);
    } else {
      writeTypeAndLength(out, 1, -1n - value);
    }
    return;
  }
  if (type === "number") {
    if (Number.isInteger(value) && Number.isSafeInteger(value)) {
      if (value >= 0) {
        writeTypeAndLength(out, 0, value);
      } else {
        writeTypeAndLength(out, 1, -1 - value);
      }
      return;
    }
    const buf = new ArrayBuffer(8);
    new DataView(buf).setFloat64(0, value, false);
    out.push(0xfb, ...new Uint8Array(buf));
    return;
  }
  if (type === "string") {
    const encoded = textEncoder.encode(value);
    writeTypeAndLength(out, 3, encoded.length);
    for (let i = 0; i < encoded.length; i += 1) {
      out.push(encoded[i]);
    }
    return;
  }
  if (value instanceof Uint8Array) {
    writeTypeAndLength(out, 2, value.length);
    for (let i = 0; i < value.length; i += 1) {
      out.push(value[i]);
    }
    return;
  }
  if (Array.isArray(value)) {
    writeTypeAndLength(out, 4, value.length);
    for (let i = 0; i < value.length; i += 1) {
      encodeValue(out, value[i]);
    }
    return;
  }
  if (type === "object") {
    const entries = Object.entries(value).filter(([, v]) => v !== undefined);
    writeTypeAndLength(out, 5, entries.length);
    for (let i = 0; i < entries.length; i += 1) {
      const [k, v] = entries[i];
      encodeValue(out, k);
      encodeValue(out, v);
    }
    return;
  }
  throw new TypeError(`Unsupported CBOR value type: ${type}`);
};

export const encodeCbor = (value) => {
  const out = [];
  encodeValue(out, value);
  return new Uint8Array(out);
};

const MAX_SAFE = BigInt(Number.MAX_SAFE_INTEGER);
const MIN_SAFE = BigInt(Number.MIN_SAFE_INTEGER);

const decodeHalfFloat = (half) => {
  const exp = (half >> 10) & 0x1f;
  const mant = half & 0x3ff;
  const sign = (half & 0x8000) !== 0 ? -1 : 1;
  if (exp === 0) return sign * mant * Math.pow(2, -24);
  if (exp === 31) return mant === 0 ? sign * Infinity : NaN;
  return sign * (1 + mant / 1024) * Math.pow(2, exp - 15);
};

export const decodeCbor = (input) => {
  let bytes;
  if (input instanceof Uint8Array) {
    bytes = input;
  } else if (input instanceof ArrayBuffer) {
    bytes = new Uint8Array(input);
  } else {
    throw new TypeError("CBOR input must be Uint8Array or ArrayBuffer");
  }
  if (bytes.length === 0) {
    throw new Error("Unexpected empty CBOR input");
  }

  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
  let offset = 0;

  const ensure = (n) => {
    if (offset + n > bytes.length) {
      throw new Error("Unexpected end of CBOR data");
    }
  };

  const readUint = (info) => {
    if (info < 24) return BigInt(info);
    if (info === 24) {
      ensure(1);
      const v = view.getUint8(offset);
      offset += 1;
      return BigInt(v);
    }
    if (info === 25) {
      ensure(2);
      const v = view.getUint16(offset, false);
      offset += 2;
      return BigInt(v);
    }
    if (info === 26) {
      ensure(4);
      const v = view.getUint32(offset, false);
      offset += 4;
      return BigInt(v);
    }
    if (info === 27) {
      ensure(8);
      const v = view.getBigUint64(offset, false);
      offset += 8;
      return v;
    }
    throw new Error(`Invalid CBOR additional info: ${info}`);
  };

  const readUintLen = (info) => {
    const big = readUint(info);
    if (big > MAX_SAFE) {
      throw new Error("CBOR length exceeds safe integer range");
    }
    return Number(big);
  };

  const readValue = (depth) => {
    if (depth > 64) {
      throw new Error("CBOR nesting depth limit exceeded");
    }
    ensure(1);
    const initial = view.getUint8(offset);
    offset += 1;
    const major = initial >> 5;
    const info = initial & 0x1f;

    switch (major) {
      case 0: {
        const big = readUint(info);
        return big <= MAX_SAFE ? Number(big) : big.toString();
      }
      case 1: {
        const neg = -1n - readUint(info);
        return neg >= MIN_SAFE ? Number(neg) : neg.toString();
      }
      case 2: {
        if (info === 31) {
          const chunks = [];
          let total = 0;
          while (true) {
            ensure(1);
            if (view.getUint8(offset) === 0xff) {
              offset += 1;
              break;
            }
            const head = view.getUint8(offset);
            offset += 1;
            if (head >> 5 !== 2 || (head & 0x1f) === 31) {
              throw new Error("Invalid indefinite CBOR byte string chunk");
            }
            const len = readUintLen(head & 0x1f);
            ensure(len);
            const slice = bytes.subarray(offset, offset + len);
            offset += len;
            chunks.push(slice);
            total += len;
          }
          const merged = new Uint8Array(total);
          let pos = 0;
          for (let i = 0; i < chunks.length; i += 1) {
            merged.set(chunks[i], pos);
            pos += chunks[i].length;
          }
          return `0x${bytesToHex(merged).replace(/ /g, "")}`;
        }
        const len = readUintLen(info);
        ensure(len);
        const slice = bytes.subarray(offset, offset + len);
        offset += len;
        return `0x${bytesToHex(slice).replace(/ /g, "")}`;
      }
      case 3: {
        if (info === 31) {
          let result = "";
          while (true) {
            ensure(1);
            if (view.getUint8(offset) === 0xff) {
              offset += 1;
              break;
            }
            const head = view.getUint8(offset);
            offset += 1;
            if (head >> 5 !== 3 || (head & 0x1f) === 31) {
              throw new Error("Invalid indefinite CBOR text string chunk");
            }
            const len = readUintLen(head & 0x1f);
            ensure(len);
            result += textDecoder.decode(bytes.subarray(offset, offset + len));
            offset += len;
          }
          return result;
        }
        const len = readUintLen(info);
        ensure(len);
        const text = textDecoder.decode(bytes.subarray(offset, offset + len));
        offset += len;
        return text;
      }
      case 4: {
        const arr = [];
        if (info === 31) {
          while (true) {
            ensure(1);
            if (view.getUint8(offset) === 0xff) {
              offset += 1;
              break;
            }
            arr.push(readValue(depth + 1));
          }
          return arr;
        }
        const len = readUintLen(info);
        for (let i = 0; i < len; i += 1) {
          arr.push(readValue(depth + 1));
        }
        return arr;
      }
      case 5: {
        const obj = {};
        if (info === 31) {
          while (true) {
            ensure(1);
            if (view.getUint8(offset) === 0xff) {
              offset += 1;
              break;
            }
            const k = readValue(depth + 1);
            obj[String(k)] = readValue(depth + 1);
          }
          return obj;
        }
        const len = readUintLen(info);
        for (let i = 0; i < len; i += 1) {
          const k = readValue(depth + 1);
          obj[String(k)] = readValue(depth + 1);
        }
        return obj;
      }
      case 6: {
        // Skip semantic tag number and decode tagged payload
        readUint(info);
        return readValue(depth + 1);
      }
      case 7: {
        if (info === 20) return false;
        if (info === 21) return true;
        if (info === 22) return null;
        if (info === 23) return undefined;
        if (info === 24) {
          ensure(1);
          const simple = view.getUint8(offset);
          offset += 1;
          return simple;
        }
        if (info === 25) {
          ensure(2);
          const half = view.getUint16(offset, false);
          offset += 2;
          return decodeHalfFloat(half);
        }
        if (info === 26) {
          ensure(4);
          const f = view.getFloat32(offset, false);
          offset += 4;
          return f;
        }
        if (info === 27) {
          ensure(8);
          const f = view.getFloat64(offset, false);
          offset += 8;
          return f;
        }
        throw new Error(`Unsupported CBOR simple/float info: ${info}`);
      }
      default:
        throw new Error(`Invalid CBOR major type: ${major}`);
    }
  };

  const result = readValue(0);
  if (offset !== bytes.length) {
    throw new Error(`Trailing CBOR bytes: consumed ${offset} of ${bytes.length}`);
  }
  return result;
};
