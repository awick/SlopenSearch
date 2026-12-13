// Port of org.HdrHistogram.DoubleHistogram / AbstractHistogram semantics
// (as used by OpenSearch HdrPercentilesAggregator / HdrPercentileRanksAggregator)
// using sparse bucket storage in O(1) memory relative to sample count.

use std::collections::BTreeMap;

pub struct HdrHistogram {
    sub_bucket_half_count_magnitude: u32,
    sub_bucket_half_count: u64,
    sub_bucket_count: u64,
    sub_bucket_mask: u64,
    leading_zero_count_base: u32,
    counts_array_length: i64,
    internal_ratio: i64,
    low: f64,
    high: f64,
    ratio: f64,
    has_non_zero: bool,
    total_count: i64,
    counts: BTreeMap<i64, i64>,
}

fn bucket_index_for(leading_zero_count_base: u32, sub_bucket_mask: u64, value: u64) -> i32 {
    (leading_zero_count_base as i32) - ((value | sub_bucket_mask).leading_zeros() as i32)
}

impl HdrHistogram {
    pub fn new(sig_digits: u32) -> Self {
        let sig_digits = sig_digits.min(5);
        let largest = 2 * 10u64.pow(sig_digits);
        let mut m = 0u32;
        while (1u64 << m) < largest {
            m += 1;
        }
        let sub_bucket_half_count_magnitude = m - 1;
        let sub_bucket_count = 1u64 << m;
        let sub_bucket_half_count = sub_bucket_count / 2;
        let sub_bucket_mask = sub_bucket_count - 1;

        let internal_ratio: i64 = 1 << (64 - 2u64.leading_zeros() + 1);
        let low = 2f64.powf(800.0);
        let mut h = HdrHistogram {
            sub_bucket_half_count_magnitude,
            sub_bucket_half_count,
            sub_bucket_count,
            sub_bucket_mask,
            leading_zero_count_base: 64 - m,
            counts_array_length: 0,
            internal_ratio,
            low,
            high: low * internal_ratio as f64,
            ratio: low / sub_bucket_half_count as f64,
            has_non_zero: false,
            total_count: 0,
            counts: BTreeMap::new(),
        };
        h.update_counts_array_length();
        h
    }

    fn update_counts_array_length(&mut self) {
        let integer_value_range = self.sub_bucket_half_count as i64 * self.internal_ratio;
        let highest = integer_value_range - 1;
        let mut smallest = self.sub_bucket_count as i64;
        let mut buckets: i64 = 1;
        while smallest <= highest {
            smallest <<= 1;
            buckets += 1;
        }
        self.counts_array_length = (buckets + 1) * self.sub_bucket_half_count as i64;
    }

    fn set_range(&mut self, low: f64, high: f64) {
        self.low = low;
        self.high = high;
        self.ratio = low / self.sub_bucket_half_count as f64;
    }

    fn counts_index(&self, value: i64) -> i64 {
        let value = value as u64;
        let bucket_index =
            bucket_index_for(self.leading_zero_count_base, self.sub_bucket_mask, value);
        let sub_bucket_index = value >> bucket_index;
        ((bucket_index as i64 + 1) << self.sub_bucket_half_count_magnitude)
            + (sub_bucket_index as i64 - self.sub_bucket_half_count as i64)
    }

    fn value_from_index(&self, index: i64) -> i64 {
        let mut bucket_index = (index >> self.sub_bucket_half_count_magnitude) - 1;
        let mut sub_bucket_index = (index & (self.sub_bucket_half_count as i64 - 1))
            + self.sub_bucket_half_count as i64;
        if bucket_index < 0 {
            sub_bucket_index -= self.sub_bucket_half_count as i64;
            bucket_index = 0;
        }
        sub_bucket_index << bucket_index
    }

    fn size_of_equivalent_value_range(&self, value: i64) -> i64 {
        let bucket_index =
            bucket_index_for(self.leading_zero_count_base, self.sub_bucket_mask, value as u64);
        1i64 << bucket_index
    }

    fn lowest_equivalent_value(&self, value: i64) -> i64 {
        let bucket_index =
            bucket_index_for(self.leading_zero_count_base, self.sub_bucket_mask, value as u64);
        let sub_bucket_index = (value as u64 >> bucket_index) as i64;
        sub_bucket_index << bucket_index
    }

    fn highest_equivalent_value(&self, value: i64) -> i64 {
        self.lowest_equivalent_value(value) + self.size_of_equivalent_value_range(value) - 1
    }

    pub fn record_value(&mut self, value: f64) {
        if !value.is_finite() || value < 0.0 {
            return;
        }
        if value == 0.0 {
            *self.counts.entry(0).or_insert(0) += 1;
            self.total_count += 1;
            return;
        }
        if !self.has_non_zero {
            let exp = value.log2().floor() as i32;
            let low = 2f64.powi(exp);
            self.set_range(low, low * self.internal_ratio as f64);
            self.has_non_zero = true;
        } else {
            if value < self.low {
                let mut shift = 0u32;
                let mut new_low = self.low;
                while value < new_low {
                    new_low /= 2.0;
                    shift += 1;
                }
                if shift < 50 && self.internal_ratio < (1i64 << 50) {
                    self.internal_ratio <<= shift;
                    self.update_counts_array_length();
                }
                self.set_range(new_low, new_low * self.internal_ratio as f64);
                let mut remapped = BTreeMap::new();
                for (&idx, &c) in &self.counts {
                    if idx == 0 {
                        *remapped.entry(0).or_insert(0) += c;
                        continue;
                    }
                    let v = self.value_from_index(idx);
                    let shifted_v = v << shift;
                    let new_idx = self.counts_index(shifted_v);
                    *remapped.entry(new_idx).or_insert(0) += c;
                }
                self.counts = remapped;
            }
            while value >= self.high {
                if self.internal_ratio < (1i64 << 50) {
                    self.internal_ratio <<= 1;
                    self.update_counts_array_length();
                    let low = self.low;
                    let high = low * self.internal_ratio as f64;
                    self.set_range(low, high);
                } else {
                    break;
                }
            }
        }
        let iv = (value * (1.0 / self.ratio)) as i64;
        let idx = self.counts_index(iv);
        *self.counts.entry(idx).or_insert(0) += 1;
        self.total_count += 1;
    }

    pub fn value_at_percentile(&self, percentile: f64) -> f64 {
        let total = self.total_count;
        if total == 0 {
            return 0.0;
        }
        let requested = next_after_down(percentile).clamp(0.0, 100.0);
        let mut count_at = (requested * total as f64 / 100.0).ceil() as i64;
        if count_at < 1 {
            count_at = 1;
        }
        let mut cum = 0i64;
        for (idx, c) in &self.counts {
            cum += *c;
            if cum >= count_at {
                let va = self.value_from_index(*idx);
                let res = if percentile == 0.0 {
                    self.lowest_equivalent_value(va)
                } else {
                    self.highest_equivalent_value(va)
                };
                return res as f64 * self.ratio;
            }
        }
        0.0
    }

    pub fn percentile_at_or_below_value(&self, value: f64) -> f64 {
        let total = self.total_count;
        if total == 0 {
            return 100.0;
        }
        if value < 0.0 {
            return 0.0;
        }
        if !self.has_non_zero {
            return 100.0;
        }
        let target = if value >= self.high {
            self.counts_array_length - 1
        } else {
            let mut iv = (value * (1.0 / self.ratio)) as i64;
            if iv < 0 {
                iv = 0;
            }
            self.counts_index(iv).min(self.counts_array_length - 1)
        };
        let mut cum = 0i64;
        for (idx, c) in &self.counts {
            if *idx <= target {
                cum += *c;
            } else {
                break;
            }
        }
        100.0 * cum as f64 / total as f64
    }
}

fn next_after_down(x: f64) -> f64 {
    if x <= 0.0 {
        x
    } else {
        f64::from_bits(x.to_bits() - 1)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn hdr_opensearch_parity() {
        let mut h = HdrHistogram::new(3);
        for v in [10.0, 20.0, 30.0, 40.0, 50.0] {
            h.record_value(v);
        }
        assert_eq!(h.value_at_percentile(1.0), 10.0);
        assert_eq!(h.value_at_percentile(25.0), 20.0078125);
        assert_eq!(h.value_at_percentile(50.0), 30.0078125);
        assert_eq!(h.value_at_percentile(75.0), 40.0234375);
        assert_eq!(h.value_at_percentile(99.0), 50.0234375);
        assert_eq!(h.percentile_at_or_below_value(10.0), 20.0);
        assert_eq!(h.percentile_at_or_below_value(25.0), 40.0);
        assert_eq!(h.percentile_at_or_below_value(50.0), 100.0);
    }

    #[test]
    fn hdr_large_and_zero_and_descending() {
        let mut h3 = HdrHistogram::new(3);
        for i in 1..=2000 {
            h3.record_value(i as f64);
        }
        assert_eq!(h3.value_at_percentile(1.0), 20.0146484375);
        assert_eq!(h3.value_at_percentile(50.0), 1000.4990234375);
        assert_eq!(h3.value_at_percentile(99.0), 1980.9990234375);

        let mut hd = HdrHistogram::new(3);
        hd.record_value(0.0);
        for i in (1..=500).rev() {
            hd.record_value(i as f64);
        }
        hd.record_value(0.0);
        assert_eq!(hd.value_at_percentile(0.0), 0.0);
        assert!((hd.value_at_percentile(50.0) - 250.0).abs() < 1.0);
    }
}
