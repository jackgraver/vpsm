//! LZ4 block compression, for sealed spool segments.
//!
//! OTLP/JSON repeats nearly everything from one sample to the next, so even
//! a plain LZ with a 64 KiB window shrinks a segment about twentyfold.
//! Deflate would roughly double that, at the price of a dependency.
//!
//! The output is a standard LZ4 *block* behind its uncompressed length as a
//! little-endian u32, so other tools can read it (python's
//! `lz4.block.decompress` takes exactly this).

const MIN_MATCH: usize = 4;
const MAX_DISTANCE: usize = 65535;
/// The format wants the last 5 bytes literal, and no match starting within
/// the last 12.
const LAST_LITERALS: usize = 5;
const MATCH_START_LIMIT: usize = 12;
const HASH_BITS: u32 = 14;
/// A block cannot expand further than this, which bounds what a corrupt
/// length can make `decompress` allocate.
const MAX_RATIO: usize = 255;

/// `src` must be under 4 GiB; segments are around one MiB.
pub fn compress(src: &[u8]) -> Vec<u8> {
    let mut out = Vec::with_capacity(src.len() / 8 + 16);
    out.extend_from_slice(&(src.len() as u32).to_le_bytes());

    // Positions are stored plus one, so zero means empty.
    let mut table = vec![0u32; 1 << HASH_BITS];
    let mut anchor = 0;
    let mut i = 0;
    while i + MATCH_START_LIMIT < src.len() {
        let slot = &mut table[hash(&src[i..i + MIN_MATCH])];
        let candidate = *slot as usize;
        *slot = i as u32 + 1;
        if candidate == 0
            || i + 1 - candidate > MAX_DISTANCE
            || src[candidate - 1..][..MIN_MATCH] != src[i..][..MIN_MATCH]
        {
            i += 1;
            continue;
        }
        let from = candidate - 1;
        let limit = src.len() - LAST_LITERALS - i;
        let mut len = MIN_MATCH;
        while len < limit && src[from + len] == src[i + len] {
            len += 1;
        }
        sequence(&mut out, &src[anchor..i], Some((i - from, len)));
        i += len;
        anchor = i;
    }
    sequence(&mut out, &src[anchor..], None);
    out
}

/// `None` if `src` is not something `compress` could have produced.
pub fn decompress(src: &[u8]) -> Option<Vec<u8>> {
    let (header, mut rest) = src.split_first_chunk::<4>()?;
    let size = u32::from_le_bytes(*header) as usize;
    if size > rest.len().saturating_mul(MAX_RATIO) {
        return None;
    }
    let mut out = Vec::with_capacity(size);
    loop {
        let token = take(&mut rest, 1)?[0];
        let literals = length(&mut rest, token >> 4)?;
        out.extend_from_slice(take(&mut rest, literals)?);
        if rest.is_empty() {
            return (out.len() == size).then_some(out);
        }

        let distance = take(&mut rest, 2)?;
        let distance = u16::from_le_bytes([distance[0], distance[1]]) as usize;
        let mut len = length(&mut rest, token & 15)?.checked_add(MIN_MATCH)?;
        if distance == 0 || distance > out.len() || len > size - out.len().min(size) {
            return None;
        }
        // A match may overlap its own output, so copy at most what exists.
        let from = out.len() - distance;
        while len > 0 {
            let n = len.min(out.len() - from);
            out.extend_from_within(from..from + n);
            len -= n;
        }
    }
}

fn hash(four: &[u8]) -> usize {
    let word = u32::from_le_bytes([four[0], four[1], four[2], four[3]]);
    (word.wrapping_mul(2_654_435_761) >> (32 - HASH_BITS)) as usize
}

/// One LZ4 sequence: literals, then a match unless this is the last one.
fn sequence(out: &mut Vec<u8>, literals: &[u8], found: Option<(usize, usize)>) {
    let match_extra = found.map_or(0, |(_, len)| len - MIN_MATCH);
    out.push(((literals.len().min(15) as u8) << 4) | match_extra.min(15) as u8);
    push_length(out, literals.len());
    out.extend_from_slice(literals);
    if let Some((distance, _)) = found {
        out.extend_from_slice(&(distance as u16).to_le_bytes());
        push_length(out, match_extra);
    }
}

/// The part of a length that does not fit the token's four bits.
fn push_length(out: &mut Vec<u8>, len: usize) {
    let Some(mut rest) = len.checked_sub(15) else { return };
    while rest >= 255 {
        out.push(255);
        rest -= 255;
    }
    out.push(rest as u8);
}

fn length(src: &mut &[u8], nibble: u8) -> Option<usize> {
    let mut len = nibble as usize;
    if nibble == 15 {
        loop {
            let byte = take(src, 1)?[0];
            len = len.checked_add(byte as usize)?;
            if byte != 255 {
                break;
            }
        }
    }
    Some(len)
}

fn take<'a>(src: &mut &'a [u8], n: usize) -> Option<&'a [u8]> {
    let (head, tail) = src.split_at_checked(n)?;
    *src = tail;
    Some(head)
}

#[cfg(test)]
mod tests {
    use super::*;

    /// Deterministic noise, so failures reproduce.
    fn noise(n: usize, mut seed: u32) -> Vec<u8> {
        (0..n)
            .map(|_| {
                seed ^= seed << 13;
                seed ^= seed >> 17;
                seed ^= seed << 5;
                seed as u8
            })
            .collect()
    }

    fn round_trip(src: &[u8]) -> usize {
        let packed = compress(src);
        assert!(decompress(&packed).as_deref() == Some(src), "{} bytes", src.len());
        packed.len()
    }

    #[test]
    fn round_trips_every_shape() {
        for n in 0..600 {
            round_trip(&vec![b'a'; n]);
            round_trip(&noise(n, 7));
            round_trip(&b"abcabcabd".repeat(n / 9 + 1)[..n]);
        }
        round_trip(&noise(200_000, 1));
        round_trip(&vec![0; 1 << 20]);
        // Repeats just inside and just outside the window.
        for gap in [65_530, 65_535, 65_536, 70_000] {
            let block = noise(gap, 3);
            round_trip(&[&block[..], &block[..]].concat());
        }
    }

    #[test]
    fn repetitive_json_shrinks_a_lot() {
        let sample = include_str!(
            "../../resources/collector/internal/protocol/testdata/mini-bot-sample.json"
        );
        let text = sample.repeat(20);
        assert!(round_trip(text.as_bytes()) * 10 < text.len());
    }

    #[test]
    fn decodes_a_block_from_the_format_spec() {
        // "abcd", then a match of 8 at distance 4, then five literals.
        let block = [&[17, 0, 0, 0, 0x44][..], b"abcd", &[4, 0, 0x50], b"vwxyz"].concat();
        assert_eq!(decompress(&block).unwrap(), b"abcdabcdabcdvwxyz");
    }

    #[test]
    fn damaged_input_is_refused_not_a_panic() {
        let text = b"{\"a\":1,\"b\":2}\n".repeat(50);
        let packed = compress(&text);
        for cut in 0..packed.len() {
            assert_eq!(decompress(&packed[..cut]), None, "cut at {cut}");
        }
        for i in 0..packed.len() {
            for bit in 0..8 {
                let mut bad = packed.clone();
                bad[i] ^= 1 << bit;
                let _ = decompress(&bad);
            }
        }
        for seed in 1..2000 {
            let _ = decompress(&noise(64, seed));
        }
    }
}
