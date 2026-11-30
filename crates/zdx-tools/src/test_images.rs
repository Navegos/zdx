//! Synthetic images for tests (feature `testing`). The PNGs are stored
//! without compression, so making them needs no image codec; the JPEG is a
//! fixed 4×4 black file.

/// A 4×4 black baseline JPEG.
pub const JPEG_4X4: &[u8] = include_bytes!("testdata/black-4x4.jpg");

/// An 8-bit RGB PNG whose pixels come from `pixel(x, y)`.
pub fn png_rgb(width: u32, height: u32, mut pixel: impl FnMut(u32, u32) -> [u8; 3]) -> Vec<u8> {
    png(width, height, 2, 3, |x, y, out| out.extend(pixel(x, y)))
}

/// An 8-bit RGBA PNG whose pixels come from `pixel(x, y)`.
pub fn png_rgba(width: u32, height: u32, mut pixel: impl FnMut(u32, u32) -> [u8; 4]) -> Vec<u8> {
    png(width, height, 6, 4, |x, y, out| out.extend(pixel(x, y)))
}

/// A black RGB PNG.
#[must_use]
pub fn png_black(width: u32, height: u32) -> Vec<u8> {
    png_rgb(width, height, |_, _| [0, 0, 0])
}

/// RGB noise that no codec compresses, from `seed`.
pub fn png_noise(width: u32, height: u32, mut seed: u32) -> Vec<u8> {
    png_rgb(width, height, |_, _| {
        seed = seed.wrapping_mul(1_664_525).wrapping_add(1_013_904_223);
        let [_, a, b, c] = seed.to_be_bytes();
        [a, b, c]
    })
}

/// `png` with an `eXIf` chunk holding EXIF orientation `orientation` (1 to
/// 8) right after its header.
///
/// # Panics
/// When `png` is not a PNG.
#[must_use]
pub fn png_with_orientation(png: &[u8], orientation: u8) -> Vec<u8> {
    assert_eq!(&png[..8], b"\x89PNG\r\n\x1a\n", "not a PNG");
    let mut tiff = b"MM\0\x2a\0\0\0\x08\0\x01\x01\x12\0\x03\0\0\0\x01\0".to_vec();
    tiff.extend_from_slice(&[orientation, 0, 0, 0, 0, 0, 0]);
    let header_end = 8 + 8 + 13 + 4;
    let mut out = png[..header_end].to_vec();
    chunk(&mut out, *b"eXIf", &tiff);
    out.extend_from_slice(&png[header_end..]);
    out
}

/// The width and height in a PNG's header.
///
/// # Panics
/// When `bytes` is not a PNG.
#[must_use]
pub fn png_size(bytes: &[u8]) -> (u32, u32) {
    assert_eq!(&bytes[..8], b"\x89PNG\r\n\x1a\n", "not a PNG");
    let read = |at: usize| u32::from_be_bytes(bytes[at..at + 4].try_into().unwrap());
    (read(16), read(20))
}

fn png(
    width: u32,
    height: u32,
    color_type: u8,
    channels: usize,
    mut row_pixel: impl FnMut(u32, u32, &mut Vec<u8>),
) -> Vec<u8> {
    let mut raw = Vec::with_capacity((width as usize * channels + 1) * height as usize);
    for y in 0..height {
        raw.push(0);
        for x in 0..width {
            row_pixel(x, y, &mut raw);
        }
    }
    let mut zlib = vec![0x78, 0x01];
    let mut blocks = raw.chunks(65_535).peekable();
    if blocks.peek().is_none() {
        zlib.extend([1, 0, 0, 0xff, 0xff]);
    }
    while let Some(block) = blocks.next() {
        zlib.push(u8::from(blocks.peek().is_none()));
        let len = u16::try_from(block.len()).unwrap();
        zlib.extend(len.to_le_bytes());
        zlib.extend((!len).to_le_bytes());
        zlib.extend(block);
    }
    zlib.extend(adler32(&raw).to_be_bytes());

    let mut ihdr = Vec::with_capacity(13);
    ihdr.extend(width.to_be_bytes());
    ihdr.extend(height.to_be_bytes());
    ihdr.extend([8, color_type, 0, 0, 0]);
    let mut out = b"\x89PNG\r\n\x1a\n".to_vec();
    chunk(&mut out, *b"IHDR", &ihdr);
    chunk(&mut out, *b"IDAT", &zlib);
    chunk(&mut out, *b"IEND", &[]);
    out
}

fn chunk(out: &mut Vec<u8>, kind: [u8; 4], body: &[u8]) {
    out.extend(u32::try_from(body.len()).unwrap().to_be_bytes());
    let start = out.len();
    out.extend(kind);
    out.extend(body);
    let crc = crc32(&out[start..]);
    out.extend(crc.to_be_bytes());
}

fn adler32(data: &[u8]) -> u32 {
    let (mut a, mut b) = (1u32, 0u32);
    for chunk in data.chunks(5552) {
        for &byte in chunk {
            a += u32::from(byte);
            b += a;
        }
        a %= 65_521;
        b %= 65_521;
    }
    (b << 16) | a
}

const CRC_TABLE: [u32; 256] = {
    let mut table = [0u32; 256];
    let mut n = 0;
    while n < 256 {
        let mut c = n as u32;
        let mut k = 0;
        while k < 8 {
            c = if c & 1 == 0 {
                c >> 1
            } else {
                0xedb8_8320 ^ (c >> 1)
            };
            k += 1;
        }
        table[n] = c;
        n += 1;
    }
    table
};

fn crc32(data: &[u8]) -> u32 {
    !data.iter().fold(!0u32, |crc, &byte| {
        CRC_TABLE[((crc ^ u32::from(byte)) & 0xff) as usize] ^ (crc >> 8)
    })
}
