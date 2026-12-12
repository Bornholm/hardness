// Builds zip archives from the files of a Hardness or a HardnessWorker.
//
//   const blob = await zipDirectory(hardness, "/home/user/project");
//
// Entries are deflated when the runtime has CompressionStream, stored as they
// are otherwise. There is no zip64: an archive is limited to 4 GiB and 65535
// entries, far above what the in-memory filesystem holds.

const CRC_TABLE = new Uint32Array(256).map((_, n) => {
  let c = n;
  for (let k = 0; k < 8; k++) c = c & 1 ? 0xedb88320 ^ (c >>> 1) : c >>> 1;
  return c >>> 0;
});

function crc32(bytes) {
  let crc = 0xffffffff;
  for (let i = 0; i < bytes.length; i++) crc = CRC_TABLE[(crc ^ bytes[i]) & 0xff] ^ (crc >>> 8);
  return (crc ^ 0xffffffff) >>> 0;
}

async function deflate(bytes) {
  if (typeof CompressionStream === "undefined" || bytes.length === 0) return null;
  const stream = new Blob([bytes]).stream().pipeThrough(new CompressionStream("deflate-raw"));
  const compressed = new Uint8Array(await new Response(stream).arrayBuffer());
  return compressed.length < bytes.length ? compressed : null;
}

// dosDateTime packs a date the way zip stores it, in local time.
function dosDateTime(date) {
  const year = Math.max(date.getFullYear(), 1980);
  return {
    time: (date.getHours() << 11) | (date.getMinutes() << 5) | (date.getSeconds() >> 1),
    date: ((year - 1980) << 9) | ((date.getMonth() + 1) << 5) | date.getDate(),
  };
}

// collect lists the entries below dir, each directory before its content.
async function collect(hardness, dir, prefix, out) {
  for (const entry of await hardness.listDir(dir)) {
    const name = prefix + entry.name;
    if (entry.is_dir) {
      out.push({ name: name + "/", isDir: true, modTime: entry.mod_time });
      await collect(hardness, entry.path, name + "/", out);
    } else {
      out.push({ name, isDir: false, modTime: entry.mod_time, path: entry.path });
    }
  }
  return out;
}

// zipDirectory resolves to a Blob holding dir as a zip archive. The archive
// has one top-level folder, named after dir.
export async function zipDirectory(hardness, dir) {
  const info = await hardness.stat(dir);
  if (!info.is_dir) throw new Error(`${dir} is not a directory`);
  const root = (info.name === "/" || info.name === "" ? "root" : info.name) + "/";
  const entries = await collect(hardness, info.path, root, [{ name: root, isDir: true, modTime: info.mod_time }]);

  const encoder = new TextEncoder();
  const parts = [];
  const central = [];
  let offset = 0;

  for (const entry of entries) {
    const name = encoder.encode(entry.name);
    const raw = entry.isDir ? new Uint8Array(0) : await hardness.readBytes(entry.path);
    const compressed = entry.isDir ? null : await deflate(raw);
    const body = compressed ?? raw;
    const method = compressed ? 8 : 0;
    const crc = crc32(raw);
    const { time, date } = dosDateTime(new Date(entry.modTime));
    const flags = 0x0800; // names are UTF-8

    const local = new DataView(new ArrayBuffer(30));
    local.setUint32(0, 0x04034b50, true);
    local.setUint16(4, 20, true);
    local.setUint16(6, flags, true);
    local.setUint16(8, method, true);
    local.setUint16(10, time, true);
    local.setUint16(12, date, true);
    local.setUint32(14, crc, true);
    local.setUint32(18, body.length, true);
    local.setUint32(22, raw.length, true);
    local.setUint16(26, name.length, true);
    parts.push(local.buffer, name, body);

    const record = new DataView(new ArrayBuffer(46));
    record.setUint32(0, 0x02014b50, true);
    record.setUint16(4, (3 << 8) | 20, true); // made on Unix, so the mode below applies
    record.setUint16(6, 20, true);
    record.setUint16(8, flags, true);
    record.setUint16(10, method, true);
    record.setUint16(12, time, true);
    record.setUint16(14, date, true);
    record.setUint32(16, crc, true);
    record.setUint32(20, body.length, true);
    record.setUint32(24, raw.length, true);
    record.setUint16(28, name.length, true);
    record.setUint32(38, ((entry.isDir ? 0o40755 : 0o100644) << 16) >>> 0, true);
    record.setUint32(42, offset, true);
    central.push(record.buffer, name);

    offset += 30 + name.length + body.length;
  }

  const centralSize = central.reduce((total, part) => total + part.byteLength, 0);
  const end = new DataView(new ArrayBuffer(22));
  end.setUint32(0, 0x06054b50, true);
  end.setUint16(8, entries.length, true);
  end.setUint16(10, entries.length, true);
  end.setUint32(12, centralSize, true);
  end.setUint32(16, offset, true);

  return new Blob([...parts, ...central, end.buffer], { type: "application/zip" });
}
