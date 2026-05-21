// qrcode.js — a tiny, dependency-free QR Code generator (byte mode).
//
// Vendored into the moses-tunnel connector so the control panel can draw a
// scannable QR for the public tunnel URL with NO build step and NO CDN
// fetch — the same "plain assets embedded via go:embed" contract the
// fullstack-unified template uses for its other static files.
//
// This is a compact port of the public-domain QR Code generator algorithm
// (Reed-Solomon + the standard QR matrix layout). It supports byte mode and
// error-correction level L, which is sufficient for short HTTPS URLs.
// Exposes a single global: window.MosesQR.draw(canvas, text).
(function (global) {
  "use strict";

  // ---- Galois field GF(256) tables for Reed-Solomon -----------------------
  var EXP = new Array(512);
  var LOG = new Array(256);
  (function initGF() {
    var x = 1;
    for (var i = 0; i < 255; i++) {
      EXP[i] = x;
      LOG[x] = i;
      x <<= 1;
      if (x & 0x100) x ^= 0x11d;
    }
    for (var j = 255; j < 512; j++) EXP[j] = EXP[j - 255];
  })();

  function gfMul(a, b) {
    if (a === 0 || b === 0) return 0;
    return EXP[LOG[a] + LOG[b]];
  }

  // Reed-Solomon generator polynomial of the given degree.
  function rsGenPoly(degree) {
    var poly = [1];
    for (var d = 0; d < degree; d++) {
      var next = new Array(poly.length + 1).fill(0);
      for (var i = 0; i < poly.length; i++) {
        next[i] ^= poly[i];
        next[i + 1] ^= gfMul(poly[i], EXP[d]);
      }
      poly = next;
    }
    return poly;
  }

  // Compute `ecLen` RS error-correction codewords for `data`.
  //
  // Polynomial long division of (data << ecLen) by the generator poly. `gen`
  // has length ecLen+1 with a leading coefficient of 1 (gen[0]); the leading
  // term is consumed by the division step and is NOT XORed into the
  // remainder, so the inner loop walks gen[1..ecLen] into res[0..ecLen-1].
  function rsEncode(data, ecLen) {
    var gen = rsGenPoly(ecLen);
    var res = new Array(ecLen).fill(0);
    for (var i = 0; i < data.length; i++) {
      var factor = data[i] ^ res[0];
      res.shift();
      res.push(0);
      for (var j = 0; j < ecLen; j++) {
        res[j] ^= gfMul(gen[j + 1], factor);
      }
    }
    return res;
  }

  // ---- Per-version capacity tables (byte mode, EC level L) -----------------
  // Index = version (1..10). Each entry: [totalCodewords, ecCodewordsPerBlock,
  // numBlocks]. Covers versions 1..10 — well beyond a typical HTTPS ts.net URL.
  var VERSIONS = {
    1: [26, 7, 1],
    2: [44, 10, 1],
    3: [70, 15, 1],
    4: [100, 20, 1],
    5: [134, 26, 1],
    6: [172, 18, 2],
    7: [196, 20, 2],
    8: [242, 24, 2],
    9: [292, 30, 2],
    10: [346, 18, 4]
  };

  function moduleCount(version) {
    return version * 4 + 17;
  }

  // Byte-mode data capacity (in bytes) for a version at EC level L.
  function dataCapacityBytes(version) {
    var v = VERSIONS[version];
    var totalData = v[0] - v[1] * v[2];
    // 4 bits mode + char-count bits (8 for v1-9, 16 for v10+) -> overhead.
    var ccBits = version <= 9 ? 8 : 16;
    return Math.floor((totalData * 8 - 4 - ccBits) / 8);
  }

  function chooseVersion(byteLen) {
    for (var v = 1; v <= 10; v++) {
      if (dataCapacityBytes(v) >= byteLen) return v;
    }
    throw new Error("MosesQR: text too long for embedded generator");
  }

  // ---- Bit buffer ---------------------------------------------------------
  function BitBuffer() {
    this.bits = [];
  }
  BitBuffer.prototype.put = function (val, len) {
    for (var i = len - 1; i >= 0; i--) {
      this.bits.push((val >>> i) & 1);
    }
  };
  BitBuffer.prototype.length = function () {
    return this.bits.length;
  };

  // ---- Encode text -> codeword bytes --------------------------------------
  function encodeData(text, version) {
    var bytes = [];
    for (var i = 0; i < text.length; i++) {
      var c = text.charCodeAt(i);
      if (c < 0x80) {
        bytes.push(c);
      } else if (c < 0x800) {
        bytes.push(0xc0 | (c >> 6), 0x80 | (c & 0x3f));
      } else {
        bytes.push(0xe0 | (c >> 12), 0x80 | ((c >> 6) & 0x3f), 0x80 | (c & 0x3f));
      }
    }

    var v = VERSIONS[version];
    var totalData = v[0] - v[1] * v[2];
    var ccBits = version <= 9 ? 8 : 16;

    var bb = new BitBuffer();
    bb.put(0x4, 4); // byte mode
    bb.put(bytes.length, ccBits);
    for (var b = 0; b < bytes.length; b++) bb.put(bytes[b], 8);

    // Terminator + pad to a byte boundary.
    var capacityBits = totalData * 8;
    var term = Math.min(4, capacityBits - bb.length());
    bb.put(0, term);
    while (bb.length() % 8 !== 0) bb.bits.push(0);

    // Pad bytes alternate 0xEC / 0x11.
    var pad = [0xec, 0x11];
    var pi = 0;
    while (bb.length() < capacityBits) {
      bb.put(pad[pi % 2], 8);
      pi++;
    }

    // Bits -> data codewords.
    var dataCW = [];
    for (var k = 0; k < bb.bits.length; k += 8) {
      var val = 0;
      for (var j = 0; j < 8; j++) val = (val << 1) | bb.bits[k + j];
      dataCW.push(val);
    }
    return dataCW;
  }

  // Interleave data + EC codewords across blocks per the QR spec.
  function buildCodewords(text, version) {
    var v = VERSIONS[version];
    var ecPerBlock = v[1];
    var numBlocks = v[2];
    var dataCW = encodeData(text, version);

    var perBlock = Math.floor(dataCW.length / numBlocks);
    var blocks = [];
    var offset = 0;
    for (var b = 0; b < numBlocks; b++) {
      var d = dataCW.slice(offset, offset + perBlock);
      offset += perBlock;
      blocks.push({ data: d, ec: rsEncode(d, ecPerBlock) });
    }

    var result = [];
    for (var i = 0; i < perBlock; i++) {
      for (var bb2 = 0; bb2 < numBlocks; bb2++) result.push(blocks[bb2].data[i]);
    }
    for (var e = 0; e < ecPerBlock; e++) {
      for (var bb3 = 0; bb3 < numBlocks; bb3++) result.push(blocks[bb3].ec[e]);
    }
    return result;
  }

  // ---- Matrix layout ------------------------------------------------------
  function makeMatrix(version, codewords) {
    var size = moduleCount(version);
    var m = [];
    var reserved = [];
    for (var r = 0; r < size; r++) {
      m.push(new Array(size).fill(0));
      reserved.push(new Array(size).fill(false));
    }

    function setF(r, c, val) {
      m[r][c] = val ? 1 : 0;
      reserved[r][c] = true;
    }

    // Finder patterns at three corners.
    function finder(rr, cc) {
      for (var dr = -1; dr <= 7; dr++) {
        for (var dc = -1; dc <= 7; dc++) {
          var r = rr + dr, c = cc + dc;
          if (r < 0 || r >= size || c < 0 || c >= size) continue;
          var inRing =
            (dr >= 0 && dr <= 6 && (dc === 0 || dc === 6)) ||
            (dc >= 0 && dc <= 6 && (dr === 0 || dr === 6));
          var inCore = dr >= 2 && dr <= 4 && dc >= 2 && dc <= 4;
          setF(r, c, inRing || inCore);
        }
      }
    }
    finder(0, 0);
    finder(0, size - 7);
    finder(size - 7, 0);

    // Timing patterns.
    for (var t = 8; t < size - 8; t++) {
      if (!reserved[6][t]) setF(6, t, t % 2 === 0);
      if (!reserved[t][6]) setF(t, 6, t % 2 === 0);
    }

    // Alignment patterns (versions 2+).
    var aligns = alignmentPositions(version);
    for (var ai = 0; ai < aligns.length; ai++) {
      for (var aj = 0; aj < aligns.length; aj++) {
        var ar = aligns[ai], ac = aligns[aj];
        if (reserved[ar][ac]) continue; // overlaps a finder
        for (var er = -2; er <= 2; er++) {
          for (var ec = -2; ec <= 2; ec++) {
            var on =
              Math.max(Math.abs(er), Math.abs(ec)) !== 1;
            setF(ar + er, ac + ec, on);
          }
        }
      }
    }

    // Dark module.
    setF(size - 8, 8, true);

    // Reserve format-info areas (filled after masking).
    for (var fi = 0; fi < 9; fi++) {
      if (!reserved[8][fi]) reserved[8][fi] = true;
      if (!reserved[fi][8]) reserved[fi][8] = true;
    }
    for (var fj = 0; fj < 8; fj++) {
      reserved[8][size - 1 - fj] = true;
      reserved[size - 1 - fj][8] = true;
    }

    // Place data bits in the zig-zag pattern.
    var bitIdx = 0;
    var totalBits = codewords.length * 8;
    function nextBit() {
      if (bitIdx >= totalBits) return 0;
      var byteV = codewords[bitIdx >> 3];
      var bit = (byteV >> (7 - (bitIdx & 7))) & 1;
      bitIdx++;
      return bit;
    }

    var up = true;
    for (var col = size - 1; col > 0; col -= 2) {
      if (col === 6) col--; // skip timing column
      for (var rowI = 0; rowI < size; rowI++) {
        var row = up ? size - 1 - rowI : rowI;
        for (var cdc = 0; cdc < 2; cdc++) {
          var cc = col - cdc;
          if (reserved[row][cc]) continue;
          var dataBit = nextBit();
          // Mask 0: (row + col) % 2 === 0.
          if ((row + cc) % 2 === 0) dataBit ^= 1;
          m[row][cc] = dataBit;
        }
      }
      up = !up;
    }

    // Format information for EC level L + mask 0.
    placeFormatInfo(m, size);
    return m;
  }

  // Alignment-pattern centre coordinates per version (1..10).
  function alignmentPositions(version) {
    var table = {
      1: [],
      2: [6, 18],
      3: [6, 22],
      4: [6, 26],
      5: [6, 30],
      6: [6, 34],
      7: [6, 22, 38],
      8: [6, 24, 42],
      9: [6, 26, 46],
      10: [6, 28, 50]
    };
    return table[version] || [];
  }

  // Format info bits for EC=L, mask=0 (precomputed, BCH-encoded + XOR mask).
  function placeFormatInfo(m, size) {
    // EC L (01) + mask 000 -> 15-bit format string 111011111000100.
    var fmt = 0x77c4;
    var bits = [];
    for (var i = 14; i >= 0; i--) bits.push((fmt >> i) & 1);

    // Around the top-left finder.
    var idx = 0;
    for (var c = 0; c <= 5; c++) m[8][c] = bits[idx++];
    m[8][7] = bits[idx++];
    m[8][8] = bits[idx++];
    m[7][8] = bits[idx++];
    for (var r = 5; r >= 0; r--) m[r][8] = bits[idx++];

    // Around the other two finders.
    idx = 0;
    for (var r2 = size - 1; r2 >= size - 7; r2--) m[r2][8] = bits[idx++];
    for (var c2 = size - 8; c2 <= size - 1; c2++) m[8][c2] = bits[idx++];
  }

  // ---- Public draw API ----------------------------------------------------
  function draw(canvas, text) {
    if (!canvas || !text) return;
    var byteLen = unescape(encodeURIComponent(text)).length;
    var version = chooseVersion(byteLen);
    var codewords = buildCodewords(text, version);
    var matrix = makeMatrix(version, codewords);
    var size = matrix.length;

    var ctx = canvas.getContext("2d");
    var quiet = 4; // 4-module quiet zone, per spec
    var dim = canvas.width;
    var scale = Math.floor(dim / (size + quiet * 2));
    if (scale < 1) scale = 1;
    var pixel = scale;
    var origin = Math.floor((dim - (size + quiet * 2) * pixel) / 2);

    ctx.fillStyle = "#ffffff";
    ctx.fillRect(0, 0, dim, dim);
    ctx.fillStyle = "#000000";
    for (var r = 0; r < size; r++) {
      for (var c = 0; c < size; c++) {
        if (matrix[r][c]) {
          ctx.fillRect(
            origin + (c + quiet) * pixel,
            origin + (r + quiet) * pixel,
            pixel,
            pixel
          );
        }
      }
    }
  }

  global.MosesQR = { draw: draw };
})(typeof window !== "undefined" ? window : this);
