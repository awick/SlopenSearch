// Ted Dunning's t-digest 3.x MergingDigest algorithm with K_1 (arcsin) scale
// function, matching OpenSearch's TDigestState percentiles and percentile_ranks
// semantics in O(compression) memory.

use std::cmp::Ordering;
use std::f64::consts::PI;

pub struct TDigest {
    compression: f64,
    buf_cap: usize,

    means: Vec<f64>,
    weights: Vec<f64>,

    buf_means: Vec<f64>,
    buf_weights: Vec<f64>,

    total_weight: f64,
    unmerged_weight: f64,
    min: f64,
    max: f64,
    merge_count: usize,
}

fn k1(q: f64, delta: f64) -> f64 {
    if q <= 0.0 {
        -delta / 4.0
    } else if q >= 1.0 {
        delta / 4.0
    } else {
        (delta / (2.0 * PI)) * (2.0 * q - 1.0).asin()
    }
}

fn k1_inv(k: f64, delta: f64) -> f64 {
    if k <= -delta / 4.0 {
        0.0
    } else if k >= delta / 4.0 {
        1.0
    } else {
        ((2.0 * PI * k / delta).sin() + 1.0) / 2.0
    }
}

fn weighted_avg(x1: f64, w1: f64, x2: f64, w2: f64) -> f64 {
    let x = if x1 <= x2 {
        (x1 * w1 + x2 * w2) / (w1 + w2)
    } else {
        (x2 * w2 + x1 * w1) / (w1 + w2)
    };
    x.clamp(x1.min(x2), x1.max(x2))
}

impl TDigest {
    pub fn new(compression: f64) -> Self {
        let comp = if compression.is_nan() || compression < 10.0 {
            10.0
        } else {
            compression
        };
        let max_c = (comp.ceil() as usize) + 10;
        let buf_cap = (max_c * 5).max(100);
        TDigest {
            compression: comp,
            buf_cap,
            means: Vec::with_capacity(max_c),
            weights: Vec::with_capacity(max_c),
            buf_means: Vec::with_capacity(buf_cap),
            buf_weights: Vec::with_capacity(buf_cap),
            total_weight: 0.0,
            unmerged_weight: 0.0,
            min: f64::INFINITY,
            max: f64::NEG_INFINITY,
            merge_count: 0,
        }
    }

    pub fn add(&mut self, x: f64) {
        self.add_weighted(x, 1.0);
    }

    pub fn add_weighted(&mut self, x: f64, w: f64) {
        if !x.is_finite() || !w.is_finite() || w <= 0.0 {
            return;
        }
        if x < self.min {
            self.min = x;
        }
        if x > self.max {
            self.max = x;
        }
        self.buf_means.push(x);
        self.buf_weights.push(w);
        self.unmerged_weight += w;
        if self.buf_means.len() >= self.buf_cap {
            self.compress();
        }
    }

    pub fn count(&self) -> f64 {
        self.total_weight + self.unmerged_weight
    }

    #[cfg(test)]
    pub fn centroid_count(&mut self) -> usize {
        self.compress();
        self.means.len()
    }

    pub fn compress(&mut self) {
        if self.buf_means.is_empty() {
            return;
        }
        let mut pts: Vec<(f64, f64)> =
            Vec::with_capacity(self.means.len() + self.buf_means.len());
        for (&m, &w) in self.means.iter().zip(self.weights.iter()) {
            pts.push((m, w));
        }
        for (&m, &w) in self.buf_means.iter().zip(self.buf_weights.iter()) {
            pts.push((m, w));
        }
        self.buf_means.clear();
        self.buf_weights.clear();

        pts.sort_by(|a, b| a.0.partial_cmp(&b.0).unwrap_or(Ordering::Equal));

        self.total_weight += self.unmerged_weight;
        self.unmerged_weight = 0.0;
        if self.total_weight == 0.0 || pts.is_empty() {
            self.means.clear();
            self.weights.clear();
            return;
        }

        let reverse = (self.merge_count % 2) == 1;
        self.merge_count += 1;
        if reverse {
            pts.reverse();
        }

        self.means.clear();
        self.weights.clear();

        let mut w_so_far = 0.0;
        let mut k_limit = k1(0.0, self.compression) + 1.0;
        let mut q_limit = k1_inv(k_limit, self.compression);

        let mut cur_mean = pts[0].0;
        let mut cur_weight = pts[0].1;

        for &(m, w) in &pts[1..] {
            let proposed = cur_weight + w;
            let q_next = (w_so_far + proposed) / self.total_weight;
            if q_next <= q_limit {
                cur_mean += (m - cur_mean) * w / proposed;
                cur_weight = proposed;
            } else {
                self.means.push(cur_mean);
                self.weights.push(cur_weight);
                w_so_far += cur_weight;
                k_limit = k1(w_so_far / self.total_weight, self.compression) + 1.0;
                q_limit = k1_inv(k_limit, self.compression);
                cur_mean = m;
                cur_weight = w;
            }
        }
        self.means.push(cur_mean);
        self.weights.push(cur_weight);

        if reverse {
            self.means.reverse();
            self.weights.reverse();
        }
    }

    pub fn quantile(&mut self, q: f64) -> f64 {
        self.compress();
        let n = self.means.len();
        if n == 0 || self.total_weight == 0.0 {
            return f64::NAN;
        }
        if n == 1 {
            return self.means[0];
        }
        let q = q.clamp(0.0, 1.0);
        let index = q * self.total_weight;
        if index < 1.0 {
            return self.min;
        }
        if index >= self.total_weight - 1.0 {
            return self.max;
        }

        let first_half = self.weights[0] / 2.0;
        if index < first_half {
            if self.weights[0] > 1.0 {
                return self.min
                    + (index - 1.0) / (first_half - 1.0) * (self.means[0] - self.min);
            }
            return self.means[0];
        }

        let last_half = self.weights[n - 1] / 2.0;
        if self.total_weight - index <= last_half {
            if self.weights[n - 1] > 1.0 {
                return self.max
                    - (self.total_weight - index - 1.0) / (last_half - 1.0)
                        * (self.max - self.means[n - 1]);
            }
            return self.means[n - 1];
        }

        let mut weight_so_far = first_half;
        for i in 0..n - 1 {
            let dw = (self.weights[i] + self.weights[i + 1]) / 2.0;
            if weight_so_far + dw > index {
                let mut left_unit = 0.0;
                if self.weights[i] == 1.0 {
                    if index - weight_so_far < 0.5 {
                        return self.means[i];
                    }
                    left_unit = 0.5;
                }
                let mut right_unit = 0.0;
                if self.weights[i + 1] == 1.0 {
                    if weight_so_far + dw - index <= 0.5 {
                        return self.means[i + 1];
                    }
                    right_unit = 0.5;
                }
                let z1 = index - weight_so_far - left_unit;
                let z2 = weight_so_far + dw - index - right_unit;
                return weighted_avg(self.means[i], z2, self.means[i + 1], z1);
            }
            weight_so_far += dw;
        }

        let z1 = index - self.total_weight - last_half;
        let z2 = last_half - z1;
        weighted_avg(self.means[n - 1], z1, self.max, z2)
    }

    pub fn cdf(&mut self, x: f64) -> f64 {
        self.compress();
        let n = self.means.len();
        if n == 0 || self.total_weight == 0.0 {
            return f64::NAN;
        }
        if n == 1 {
            if x < self.min {
                return 0.0;
            }
            if x > self.max {
                return 1.0;
            }
            if self.max - self.min < 1e-12 {
                return 0.5;
            }
            return (x - self.min) / (self.max - self.min);
        }
        if x < self.min {
            return 0.0;
        }
        if x > self.max {
            return 1.0;
        }

        if x == self.min {
            let mut w = 0.0;
            for i in 0..n {
                if self.means[i] == x {
                    w += self.weights[i];
                } else {
                    break;
                }
            }
            return if w > 0.0 {
                w / 2.0 / self.total_weight
            } else {
                0.0
            };
        }
        if x == self.max {
            let mut w = 0.0;
            for i in (0..n).rev() {
                if self.means[i] == x {
                    w += self.weights[i];
                } else {
                    break;
                }
            }
            return if w > 0.0 {
                (self.total_weight - w / 2.0) / self.total_weight
            } else {
                1.0
            };
        }

        if x < self.means[0] {
            if self.weights[0] > 1.0 && self.means[0] > self.min {
                return (1.0
                    + (x - self.min) / (self.means[0] - self.min) * (self.weights[0] / 2.0 - 1.0))
                    / self.total_weight;
            }
            return 0.0;
        }
        if x > self.means[n - 1] {
            if self.weights[n - 1] > 1.0 && self.max > self.means[n - 1] {
                return (self.total_weight
                    - 1.0
                    - (self.max - x) / (self.max - self.means[n - 1])
                        * (self.weights[n - 1] / 2.0 - 1.0))
                    / self.total_weight;
            }
            return 1.0;
        }

        let mut weight_so_far = 0.0;
        for i in 0..n {
            if self.means[i] == x {
                let mut eq_w = self.weights[i];
                let mut j = i + 1;
                while j < n && self.means[j] == x {
                    eq_w += self.weights[j];
                    j += 1;
                }
                return (weight_so_far + eq_w / 2.0) / self.total_weight;
            }
            if i + 1 < n && x > self.means[i] && x < self.means[i + 1] {
                let left_unit = if self.weights[i] == 1.0 { 0.5 } else { 0.0 };
                let right_unit = if self.weights[i + 1] == 1.0 { 0.5 } else { 0.0 };
                let dw = (self.weights[i] + self.weights[i + 1]) / 2.0;
                if dw <= left_unit + right_unit {
                    return (weight_so_far + self.weights[i]) / self.total_weight;
                }
                let frac = (x - self.means[i]) / (self.means[i + 1] - self.means[i]);
                return (weight_so_far
                    + self.weights[i] / 2.0
                    + left_unit
                    + frac * (dw - left_unit - right_unit))
                    / self.total_weight;
            }
            weight_so_far += self.weights[i];
        }
        1.0
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn tdigest_small_exact() {
        let mut td = TDigest::new(100.0);
        for v in [10.0, 20.0, 30.0, 40.0, 50.0] {
            td.add(v);
        }
        assert_eq!(td.quantile(0.01), 10.0);
        assert_eq!(td.quantile(0.25), 20.0);
        assert_eq!(td.quantile(0.50), 30.0);
        assert_eq!(td.quantile(0.75), 40.0);
        assert_eq!(td.quantile(0.99), 50.0);
        assert!((td.cdf(10.0) - 0.1).abs() < 1e-9);
        assert!((td.cdf(25.0) - 0.4).abs() < 1e-9);
        assert!((td.cdf(50.0) - 0.9).abs() < 1e-9);
    }

    #[test]
    fn tdigest_large_scale_bounded() {
        let mut td = TDigest::new(100.0);
        for i in 1..=2000 {
            td.add(i as f64);
        }
        assert!(td.centroid_count() <= 120);
        assert!((td.quantile(0.01) - 20.5).abs() < 1.0);
        assert!((td.quantile(0.50) - 1000.5).abs() < 2.0);
        assert!((td.quantile(0.99) - 1980.5).abs() < 1.0);
        assert!((td.cdf(1000.0) * 100.0 - 49.975).abs() < 0.25);
        assert!((td.cdf(1990.0) * 100.0 - 99.475).abs() < 0.1);
    }
}
