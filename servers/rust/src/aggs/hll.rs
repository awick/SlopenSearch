use super::hll_data::{BIAS_DATA, RAW_ESTIMATE_DATA};
use std::collections::HashSet;

// OpenSearch-compatible sparse encoding and dense HLL++ estimator.
pub(super) struct CardinalitySketch {
    precision: u32,
    sparse: HashSet<u32>,
    registers: Vec<u8>,
}

impl CardinalitySketch {
    pub fn new(threshold: Option<f64>) -> Self {
        let precision = threshold.map_or(14, |value| {
            let count = value.min((1 << 18) as f64) as u64;
            let table_bytes = (count * 4).div_ceil(3) * 4;
            (64 - table_bytes.leading_zeros()).clamp(4, 18)
        });
        Self {
            precision,
            sparse: HashSet::new(),
            registers: vec![],
        }
    }

    pub fn add(&mut self, hash: u64) {
        if !self.registers.is_empty() {
            let index = (hash >> (64 - self.precision)) as usize;
            let rank = 1
                + (hash << self.precision)
                    .leading_zeros()
                    .min(64 - self.precision);
            self.registers[index] = self.registers[index].max(rank as u8);
            return;
        }
        const SPARSE_PRECISION: u32 = 25;
        let extra_bits = SPARSE_PRECISION - self.precision;
        let key = (hash >> (64 - SPARSE_PRECISION)) as u32;
        let encoded = if key & ((1 << extra_bits) - 1) == 0 {
            let rank = 1
                + (hash << SPARSE_PRECISION)
                    .leading_zeros()
                    .min(64 - SPARSE_PRECISION);
            (key << 7) | (rank << 1) | 1
        } else {
            key << 1
        };
        self.sparse.insert(encoded);
        let register_count = 1 << self.precision;
        if self.sparse.len() <= register_count * 3 / 16 {
            return;
        }
        self.registers = vec![0; register_count];
        for entry in std::mem::take(&mut self.sparse) {
            let (key, rank) = if entry & 1 == 1 {
                (entry >> 7, ((entry >> 1) & 63) + extra_bits)
            } else {
                let key = entry >> 1;
                (key, 1 + (key << (32 - extra_bits)).leading_zeros())
            };
            let index = (key >> extra_bits) as usize;
            self.registers[index] = self.registers[index].max(rank as u8);
        }
    }

    pub fn count(&self) -> usize {
        if self.registers.is_empty() {
            return linear_cardinality(1 << 25, (1 << 25) - self.sparse.len());
        }
        let mut inverse_sum = 0.0;
        let mut zeros = 0;
        for &rank in &self.registers {
            inverse_sum += 1.0 / (1u64 << rank) as f64;
            zeros += usize::from(rank == 0);
        }
        let m = self.registers.len() as f64;
        let alpha = match self.precision {
            4 => 0.673,
            5 => 0.697,
            _ => 0.7213 / (1.0 + 1.079 / m),
        };
        let estimate = alpha * m * m / inverse_sum;
        const THRESHOLDS: [usize; 15] = [
            10, 20, 40, 80, 220, 400, 900, 1800, 3100, 6500, 11500, 20000, 50000, 120000, 350000,
        ];
        let table = (self.precision - 4) as usize;
        if zeros > 0 {
            let linear = linear_cardinality(self.registers.len(), zeros);
            if linear <= THRESHOLDS[table] {
                return linear;
            }
        }
        let bias = if estimate <= 5.0 * m {
            estimate_bias(table, estimate)
        } else {
            0.0
        };
        (estimate - bias).round() as usize
    }
}

fn linear_cardinality(total: usize, empty: usize) -> usize {
    (total as f64 * (total as f64 / empty as f64).ln()).round() as usize
}

fn estimate_bias(table: usize, estimate: f64) -> f64 {
    let (raw, bias) = (RAW_ESTIMATE_DATA[table], BIAS_DATA[table]);
    let mut weights = [0.0; 6];
    let mut start = raw.len() - weights.len();
    for (i, sample) in raw.iter().enumerate() {
        let diff = (sample - estimate).abs();
        if diff == 0.0 {
            return bias[i];
        }
        let weight = 1.0 / diff;
        let slot = i % weights.len();
        if weights[slot] >= weight {
            start = i - weights.len();
            break;
        }
        weights[slot] = weight;
    }
    let mut sum = 0.0;
    let mut total_weight = 0.0;
    for (i, weight) in weights.iter().enumerate() {
        sum += weight * bias[start + i];
        total_weight += weight;
    }
    sum / total_weight
}

// OpenSearch numeric collectors use HPPC BitMixer.mix64.
pub(super) fn numeric_hash(mut n: u64) -> u64 {
    n = (n ^ (n >> 32)).wrapping_mul(0x4cd6944c5cc20b6d);
    n = (n ^ (n >> 29)).wrapping_mul(0xfc12c5b19d3259e9);
    n ^ (n >> 32)
}

// OpenSearch keyword collectors use h1 of MurmurHash3 x64_128, seeded with zero.
pub(super) fn string_hash(value: &str) -> u64 {
    bytes_hash(value.as_bytes())
}

pub(super) fn bytes_hash(value: &[u8]) -> u64 {
    const C1: u64 = 0x87c37b91114253d5;
    const C2: u64 = 0x4cf5ad432745937f;
    let mut h1 = 0u64;
    let mut h2 = 0u64;
    let mut chunks = value.chunks_exact(16);
    for chunk in &mut chunks {
        let k1 = u64::from_le_bytes(chunk[..8].try_into().unwrap());
        let k2 = u64::from_le_bytes(chunk[8..].try_into().unwrap());
        h1 ^= k1.wrapping_mul(C1).rotate_left(31).wrapping_mul(C2);
        h1 = h1
            .rotate_left(27)
            .wrapping_add(h2)
            .wrapping_mul(5)
            .wrapping_add(0x52dce729);
        h2 ^= k2.wrapping_mul(C2).rotate_left(33).wrapping_mul(C1);
        h2 = h2
            .rotate_left(31)
            .wrapping_add(h1)
            .wrapping_mul(5)
            .wrapping_add(0x38495ab5);
    }
    let tail = chunks.remainder();
    let read = |part: &[u8]| {
        let mut bytes = [0; 8];
        bytes[..part.len()].copy_from_slice(part);
        u64::from_le_bytes(bytes)
    };
    let (first, second) = tail.split_at(tail.len().min(8));
    let (k1, k2) = (read(first), read(second));
    h1 ^= k1.wrapping_mul(C1).rotate_left(31).wrapping_mul(C2) ^ value.len() as u64;
    h2 ^= k2.wrapping_mul(C2).rotate_left(33).wrapping_mul(C1) ^ value.len() as u64;
    h1 = h1.wrapping_add(h2);
    h2 = h2.wrapping_add(h1);
    murmur_final(h1).wrapping_add(murmur_final(h2))
}

fn murmur_final(mut n: u64) -> u64 {
    n = (n ^ (n >> 33)).wrapping_mul(0xff51afd7ed558ccd);
    n = (n ^ (n >> 33)).wrapping_mul(0xc4ceb9fe1a85ec53);
    n ^ (n >> 33)
}
