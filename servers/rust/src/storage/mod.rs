//! Durable state. By default the server persists to `./data` (relative to the working
//! directory); `SLOP_DATA_DIR`, `--data-dir <dir>` or `-Epath.data=<dir>` choose another
//! directory, and `SLOP_IN_MEMORY=true` (or `--in-memory`) keeps everything in memory only.
//!
//! Layout of the data directory (file names carry a `rust-` prefix so that the Go server
//! can share a directory name without clashing; `rust.lock` keeps a second Rust server
//! off the same directory):
//! - `rust-state.json`: an atomic snapshot (write to a temp file, fsync, rename, fsync dir) of
//!   the durable cluster state, tagged with a generation number `G`;
//! - `rust-journal-G.log`: the write-ahead journal on top of that snapshot. After every
//!   request that changed durable state, one line holding all of the request's changes
//!   is appended and fsynced before the response leaves the server, so acknowledged
//!   writes survive a crash (`kill -9`). A torn last line (crash mid-write) belongs to a
//!   request that was never acknowledged and is dropped on load.
//!
//! On startup the snapshot is loaded and its journal replayed. A complete journal
//! can be reopened when recovery keeps the durable state intact. Recovery writes a
//! fresh snapshot when the journal needs compaction or durable state is rebuilt.
//! Durable: indices (settings, mappings, aliases, open/closed state, documents
//! with versions, seq_nos, routing and exact `_source` bytes, delete tombstones), index,
//! component and legacy templates, data streams, ingest and search pipelines, stored
//! scripts and persistent cluster settings. Not durable, as in OpenSearch: transient
//! cluster settings, scroll contexts and PITs. Documents that were not yet refreshed are
//! searchable after a restart (recovery refreshes the shard).
//!
//! Changes are found after each request without comparing the whole store: the
//! persisted containers of the store are `model::Tracked` and note every mutable
//! access, scalars are compared with the copy taken when they were last persisted, and
//! a marked container is compared with that copy (global metadata by its serialized
//! form, index metadata by value) before anything is written. Documents are found
//! through the write log of `model::SeqNos`: every write assigns
//! `seq_no = index_total` and bumps it, and the log names the ids that got one. When
//! the logged assignments do not account for the growth of `index_total` (a write that
//! did not record a seq_no), or seq_nos were changed other than by a write, the whole
//! index is written out again, which is always correct.

use crate::model::{DataStreamInfo, Index, Store};
use serde::ser::{Serialize, SerializeMap, Serializer};
use serde_json::{json, Map, Value};
use base64::Engine as _;
use std::collections::{HashMap, HashSet};
use std::fs::{self, File, OpenOptions};
use std::io::{self, BufWriter, Write};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Mutex, OnceLock};

const SNAPSHOT: &str = "rust-state.json";
const LOCK: &str = "rust.lock";
/// Compact the journal into a new snapshot once it grows past this size.
const COMPACT_BYTES: u64 = 64 << 20;

/// What was last persisted of one index.
struct Persisted {
    uuid: String,
    scalars: MetaScalars,
    mappings: Value,
    settings: Map<String, Value>,
    aliases: Map<String, Value>,
    field_types: HashMap<String, String>,
    counters: [i64; 4],
}

#[derive(PartialEq)]
struct MetaScalars {
    creation_date: i64,
    closed: bool,
    mapping_version: i64,
    data_stream: String,
    verified: bool,
    force_merged: bool,
}

fn meta_scalars(idx: &Index) -> MetaScalars {
    MetaScalars {
        creation_date: idx.creation_date,
        closed: idx.closed,
        mapping_version: idx.mapping_version,
        data_stream: idx.data_stream.clone(),
        verified: idx.verified,
        force_merged: idx.force_merged,
    }
}

/// Takes the persisted copy of an index and resets its change marks.
fn persisted(idx: &mut Index) -> Persisted {
    idx.mappings.take_dirty();
    idx.settings.take_dirty();
    idx.aliases.take_dirty();
    idx.field_types.take_dirty();
    idx.seq_nos.take_log();
    Persisted {
        uuid: idx.uuid.clone(),
        scalars: meta_scalars(idx),
        mappings: (*idx.mappings).clone(),
        settings: (*idx.settings).clone(),
        aliases: (*idx.aliases).clone(),
        field_types: (*idx.field_types).clone(),
        counters: counters(idx),
    }
}

struct Persister {
    dir: PathBuf,
    gen: u64,
    journal: File,
    journal_bytes: u64,
    /// The scalar counters of the global metadata and the serialized rest.
    global_scalars: [i64; 4],
    global_rest: String,
    indices: HashMap<String, Persisted>,
    /// True when async-durability frames have been written without sync_data yet.
    dirty_unsynced: bool,
    /// A partial write or a failed sync leaves durability uncertain until restart.
    failed: bool,
    /// Held (locked) for the lifetime of the process.
    _lock: File,
}

static PERSISTER: OnceLock<Mutex<Persister>> = OnceLock::new();
static WRITTEN_SEQ: AtomicU64 = AtomicU64::new(0);
static CURRENT_GEN: AtomicU64 = AtomicU64::new(0);
static SYNC_MU: Mutex<u64> = Mutex::new(0);

fn truthy(v: &str) -> bool {
    matches!(v.trim().to_ascii_lowercase().as_str(), "true" | "1" | "yes" | "on")
}

/// The data directory, or `None` in in-memory mode.
fn data_dir() -> Option<PathBuf> {
    let args: Vec<String> = std::env::args().skip(1).collect();
    let mut dir = None;
    let mut i = 0;
    while i < args.len() {
        let a = &args[i];
        if a == "--in-memory" {
            return None;
        }
        if let Some(v) = a.strip_prefix("--data-dir=").or_else(|| a.strip_prefix("-Epath.data=")) {
            dir = Some(PathBuf::from(v));
        } else if a == "--data-dir" && i + 1 < args.len() {
            dir = Some(PathBuf::from(&args[i + 1]));
            i += 1;
        }
        i += 1;
    }
    if std::env::var("SLOP_IN_MEMORY").map(|v| truthy(&v)).unwrap_or(false) {
        return None;
    }
    dir.or_else(|| match std::env::var("SLOP_DATA_DIR") {
        Ok(v) if !v.is_empty() => Some(PathBuf::from(v)),
        _ => None,
    })
    .or_else(|| Some(PathBuf::from("data")))
}

/// Builds the store: empty in in-memory mode, else recovered from the data directory
/// (created when missing).
pub fn open() -> Store {
    let dir = match data_dir() {
        Some(d) => d,
        None => return Store::new(),
    };
    match recover(&dir) {
        Ok(store) => {
            println!("slopensearch (rust): data directory {}", dir.display());
            store
        }
        Err(e) => {
            eprintln!("slopensearch (rust): cannot use data directory {}: {}", dir.display(), e);
            std::process::exit(1);
        }
    }
}

fn recover(dir: &Path) -> Result<Store, String> {
    fs::create_dir_all(dir).map_err(|e| e.to_string())?;
    let lock = OpenOptions::new()
        .create(true)
        .truncate(false)
        .write(true)
        .open(dir.join(LOCK))
        .map_err(|e| e.to_string())?;
    lock.try_lock()
        .map_err(|_| "it is in use by another slopensearch (rust) process".to_string())?;
    let mut store = Store::new();
    let mut gen = 0u64;
    let mut has_snapshot = false;
    let snap_path = dir.join(SNAPSHOT);
    if snap_path.exists() {
        let bytes = fs::read(&snap_path).map_err(|e| e.to_string())?;
        let mut snap: Value = serde_json::from_slice(&bytes).map_err(|e| format!("{}: {}", SNAPSHOT, e))?;
        drop(bytes);
        if let Some(snapshot_gen) = snap.get("gen").and_then(Value::as_u64) {
            gen = snapshot_gen;
            has_snapshot = true;
        }
        if let Some(g) = snap.get("global") {
            apply_global(&mut store, g);
        }
        for ix in snap.get_mut("indices").and_then(Value::as_array_mut).into_iter().flatten() {
            apply_index(&mut store, ix);
        }
    }
    let journal_path = dir.join(journal_name(gen));
    let mut reusable_bytes = None;
    let journal_bytes = match fs::read(&journal_path) {
        Ok(bytes) => Some(bytes),
        Err(e) if e.kind() == io::ErrorKind::NotFound => None,
        Err(e) => return Err(format!("{}: {}", journal_path.display(), e)),
    };
    if let Some(bytes) = journal_bytes {
        let mut start = 0;
        while let Some(off) = bytes[start..].iter().position(|&b| b == b'\n') {
            let end = start + off;
            let line = &bytes[start..end];
            match serde_json::from_slice::<Value>(line) {
                Ok(mut v) => {
                    for rec in v.get_mut("recs").and_then(Value::as_array_mut).into_iter().flatten() {
                        apply_record(&mut store, rec);
                    }
                    start = end + 1;
                }
                // a torn write: the request was never acknowledged
                Err(_) => break,
            }
        }
        let len = bytes.len() as u64;
        if has_snapshot && start == bytes.len() && len <= COMPACT_BYTES {
            reusable_bytes = Some(len);
        }
    }
    use rayon::prelude::*;
    let durable_changes = store.indices.par_iter_mut()
        .map(|(_, idx)| {
            let previous = reusable_bytes.map(|_| (idx.mappings.clone(), idx.field_types.clone()));
            idx.ensure_field_types();
            let sources_rewritten = crate::mapping::fields::recompute_all_doc_values(idx);
            sources_rewritten
                || previous.is_some_and(|(mappings, fields)| {
                    *mappings != *idx.mappings || *fields != *idx.field_types
                })
        })
        .reduce(|| false, |a, b| a || b);
    crate::scripting::sync_stored(&store.scripts);
    crate::model::reseed_uuid(crate::model::now_millis() as u64 ^ ((std::process::id() as u64) << 32));

    let existing = reusable_bytes.filter(|_| !durable_changes).and_then(|len| {
        let journal = OpenOptions::new().append(true).open(&journal_path).ok()?;
        if journal.metadata().ok()?.len() != len {
            return None;
        }
        journal.sync_all().ok()?;
        Some((journal, len))
    });
    let (active_gen, journal, journal_bytes) = match existing {
        Some((journal, len)) => (gen, journal, len),
        None => (gen + 1, create_journal(dir, gen + 1).map_err(|e| e.to_string())?, 0),
    };
    let mut p = Persister {
        dir: dir.to_path_buf(),
        gen: active_gen,
        journal,
        journal_bytes,
        global_scalars: [0; 4],
        global_rest: String::new(),
        indices: HashMap::new(),
        dirty_unsynced: false,
        failed: false,
        _lock: lock,
    };
    if active_gen == gen {
        let scalars = global_scalars(&store);
        let rest = global_rest(&store);
        p.reset_persisted_state(&mut store, scalars, rest);
    } else {
        p.write_snapshot(&mut store, active_gen).map_err(|e| e.to_string())?;
    }
    crate::model::tracked::enable_write_log();
    remove_stale_journals(dir, p.gen);
    let _ = PERSISTER.set(Mutex::new(p));
    // Background syncer for indices configured with index.translog.durability: async.
    std::thread::spawn(|| loop {
        std::thread::sleep(std::time::Duration::from_secs(5));
        if flush().is_err() {
            break;
        }
    });
    Ok(store)
}

fn journal_name(gen: u64) -> String {
    format!("rust-journal-{}.log", gen)
}

fn create_journal(dir: &Path, gen: u64) -> io::Result<File> {
    let f = OpenOptions::new()
        .create(true)
        .truncate(true)
        .write(true)
        .open(dir.join(journal_name(gen)))?;
    f.sync_all()?;
    sync_dir(dir)?;
    Ok(f)
}

fn remove_stale_journals(dir: &Path, keep: u64) {
    let keep = journal_name(keep);
    if let Ok(entries) = fs::read_dir(dir) {
        for e in entries.flatten() {
            let name = e.file_name().to_string_lossy().to_string();
            if name.starts_with("rust-journal-") && name.ends_with(".log") && name != keep {
                let _ = fs::remove_file(e.path());
            }
        }
    }
}

fn sync_dir(dir: &Path) -> io::Result<()> {
    File::open(dir)?.sync_all()
}

fn global_async_durability() -> bool {
    std::env::var("SLOP_TRANSLOG_DURABILITY")
        .map(|v| v.trim().eq_ignore_ascii_case("async"))
        .unwrap_or(false)
}

fn index_async_durability(idx: &Index) -> bool {
    idx.settings
        .get("index.translog.durability")
        .and_then(Value::as_str)
        .map(|s| s.trim().eq_ignore_ascii_case("async"))
        .unwrap_or(false)
}

pub fn enabled() -> bool {
    PERSISTER.get().is_some()
}

pub fn failed() -> bool {
    PERSISTER.get().is_some_and(|p| p.lock().unwrap_or_else(|e| e.into_inner()).failed)
}

/// Syncs any buffered async-durability journal writes to disk.
pub fn flush() -> io::Result<()> {
    if let Some(p) = PERSISTER.get() {
        return p.lock().unwrap_or_else(|e| e.into_inner()).flush();
    }
    Ok(())
}

/// Journals a potentially mutating request while the caller holds the store lock,
/// returning a sync token if the caller should call [`sync_to`] after releasing the lock.
pub fn record_request(store: &mut Store) -> io::Result<Option<(u64, u64, File)>> {
    if let Some(p) = PERSISTER.get() {
        return p.lock().unwrap_or_else(|e| e.into_inner()).persist_deferred(store);
    }
    Ok(None)
}

/// Completes a group-committed fsync for a token returned by [`record_request`].
/// Must be called after releasing the store write lock so concurrent writers
/// can append to the journal and share a single `sync_data()`.
pub fn sync_to(token: (u64, u64, File)) -> io::Result<()> {
    let (seq, gen, file) = token;
    let mut synced = SYNC_MU.lock().unwrap_or_else(|e| e.into_inner());
    if *synced >= seq {
        return Ok(());
    }
    let latest = WRITTEN_SEQ.load(Ordering::Acquire);
    let cur_gen = CURRENT_GEN.load(Ordering::Acquire);
    if let Err(e) = file.sync_data() {
        if let Some(p) = PERSISTER.get() {
            let mut g = p.lock().unwrap_or_else(|e| e.into_inner());
            return Err(g.fail("sync journal", e));
        }
        return Err(e);
    }
    if cur_gen == gen && latest >= seq {
        *synced = (*synced).max(latest);
    } else {
        *synced = (*synced).max(seq);
    }
    Ok(())
}

/// Journals a potentially mutating request while the caller holds the store lock.
pub fn after_request(store: &mut Store) -> io::Result<()> {
    if let Some(tok) = record_request(store)? {
        sync_to(tok)?;
    }
    Ok(())
}

impl Persister {
    fn check_failure(&self) -> io::Result<()> {
        if self.failed {
            return Err(io::Error::other("storage journal is unavailable"));
        }
        Ok(())
    }

    fn fail(&mut self, operation: &str, error: io::Error) -> io::Error {
        self.failed = true;
        eprintln!("slopensearch (rust): {}: {}", operation, error);
        error
    }

    fn flush(&mut self) -> io::Result<()> {
        self.check_failure()?;
        if self.dirty_unsynced {
            self.journal.sync_data().map_err(|e| self.fail("sync journal", e))?;
            self.dirty_unsynced = false;
        }
        Ok(())
    }

    #[cfg(test)]
    fn persist(&mut self, store: &mut Store) -> io::Result<()> {
        if let Some((_, _, file)) = self.persist_deferred(store)? {
            file.sync_data().map_err(|e| self.fail("sync journal", e))?;
        }
        Ok(())
    }

    fn persist_deferred(&mut self, store: &mut Store) -> io::Result<Option<(u64, u64, File)>> {
        self.check_failure()?;
        let (recs, sync_needed) = self.diff(store);
        if recs.is_empty() {
            return Ok(None);
        }
        let mut line = Vec::with_capacity(recs.iter().map(|r| r.len() + 1).sum::<usize>() + 12);
        line.extend_from_slice(b"{\"recs\":[");
        for (i, r) in recs.iter().enumerate() {
            if i > 0 {
                line.push(b',');
            }
            line.extend_from_slice(r.as_bytes());
        }
        line.extend_from_slice(b"]}\n");
        self.journal.write_all(&line).map_err(|e| self.fail("append journal", e))?;
        self.dirty_unsynced = true;
        self.journal_bytes += line.len() as u64;
        CURRENT_GEN.store(self.gen, Ordering::Release);
        let seq = WRITTEN_SEQ.fetch_add(1, Ordering::AcqRel) + 1;
        if self.journal_bytes > COMPACT_BYTES {
            self.compact(store).map_err(|e| self.fail("compact journal", e))?;
            self.dirty_unsynced = false;
            CURRENT_GEN.store(self.gen, Ordering::Release);
            let mut synced = SYNC_MU.lock().unwrap_or_else(|e| e.into_inner());
            *synced = (*synced).max(seq);
            return Ok(None);
        }
        if sync_needed && !global_async_durability() {
            let dup = self.journal.try_clone().map_err(|e| self.fail("clone journal fd", e))?;
            self.dirty_unsynced = false;
            return Ok(Some((seq, self.gen, dup)));
        }
        Ok(None)
    }

    /// The journal records (serialized) of everything that changed since the last call,
    /// plus whether a synchronous fsync is required (false if only async-durability
    /// indices changed).
    fn diff(&mut self, store: &mut Store) -> (Vec<String>, bool) {
        let mut recs = Vec::new();
        let mut sync_needed = false;
        let scalars = global_scalars(store);
        let maps_dirty = take_global_dirty(store);
        let mut global_changed = scalars != self.global_scalars;
        if maps_dirty {
            let rest = global_rest(store);
            if rest != self.global_rest {
                self.global_rest = rest;
                global_changed = true;
            }
        }
        if global_changed {
            self.global_scalars = scalars;
            recs.push(format!("{{\"t\":\"global\",\"v\":{}}}", global_string(scalars, &self.global_rest)));
            sync_needed = true;
        }
        let gone: Vec<String> = self
            .indices
            .keys()
            .filter(|n| !store.indices.contains_key(*n))
            .cloned()
            .collect();
        for name in gone {
            self.indices.remove(&name);
            recs.push(json!({"t": "drop", "name": name}).to_string());
            sync_needed = true;
        }
        let mut names: Vec<String> = store.indices.keys().cloned().collect();
        names.sort();
        for name in names {
            let idx = store.indices.get_mut(&name).unwrap();
            let before_recs = recs.len();
            let is_async = index_async_durability(idx);
            let t = match self.indices.get_mut(&name) {
                Some(t) if t.uuid == idx.uuid => t,
                _ => {
                    let record = IndexRecord { idx, tagged: true };
                    recs.push(serde_json::to_string(&record).expect("index record serializes to JSON"));
                    self.indices.insert(name, persisted(idx));
                    if !is_async {
                        sync_needed = true;
                    }
                    continue;
                }
            };
            let mut meta_changed = false;
            let scalars = meta_scalars(idx);
            if scalars != t.scalars {
                t.scalars = scalars;
                meta_changed = true;
            }
            if idx.mappings.take_dirty() && *idx.mappings != t.mappings {
                t.mappings = (*idx.mappings).clone();
                meta_changed = true;
            }
            if idx.settings.take_dirty() && *idx.settings != t.settings {
                t.settings = (*idx.settings).clone();
                meta_changed = true;
            }
            if idx.aliases.take_dirty() && *idx.aliases != t.aliases {
                t.aliases = (*idx.aliases).clone();
                meta_changed = true;
            }
            if idx.field_types.take_dirty() && *idx.field_types != t.field_types {
                t.field_types = (*idx.field_types).clone();
                meta_changed = true;
            }
            if meta_changed {
                recs.push(json!({"t": "meta", "name": name, "meta": index_meta(idx)}).to_string());
            }
            let (log, untracked) = idx.seq_nos.take_log();
            let wm = t.counters[0];
            let mut full = untracked;
            if !full && wm != idx.index_total {
                let fresh = log.iter().filter(|(_, s)| *s >= wm).count() as i64;
                if fresh < idx.index_total - wm {
                    full = true;
                } else {
                    let mut seen = HashSet::new();
                    let mut changed: Vec<(&String, i64)> = log
                        .iter()
                        .filter(|(id, s)| *s >= wm && seen.insert(id))
                        .map(|(id, _)| (id, idx.seq_nos.get(id).copied().unwrap_or(-1)))
                        .collect();
                    changed.sort_by_key(|(_, s)| *s);
                    for (id, _) in changed {
                        let record = DocRecord { idx, id, tagged: true };
                        recs.push(serde_json::to_string(&record).expect("document record serializes to JSON"));
                    }
                }
            }
            let counters = counters(idx);
            if full {
                let record = IndexRecord { idx, tagged: true };
                recs.push(serde_json::to_string(&record).expect("index record serializes to JSON"));
                self.indices.insert(name, persisted(idx));
            } else if t.counters != counters {
                recs.push(json!({"t": "counters", "name": name, "v": counters.to_vec()}).to_string());
                t.counters = counters;
            }
            if recs.len() > before_recs && !is_async {
                sync_needed = true;
            }
        }
        (recs, sync_needed)
    }

    fn write_snapshot(&mut self, store: &mut Store, gen: u64) -> io::Result<()> {
        let mut names: Vec<&String> = store.indices.keys().collect();
        names.sort();
        let indices: Vec<_> = names
            .into_iter()
            .map(|name| IndexRecord { idx: &store.indices[name], tagged: false })
            .collect();
        let scalars = global_scalars(store);
        let rest = global_rest(store);
        let tmp = self.dir.join(format!("{}.tmp", SNAPSHOT));
        {
            let file = File::create(&tmp)?;
            let mut writer = BufWriter::new(file);
            write!(
                writer,
                "{{\"gen\":{},\"global\":{},\"indices\":",
                gen,
                global_string(scalars, &rest),
            )?;
            serde_json::to_writer(&mut writer, &indices)?;
            writer.write_all(b"}")?;
            writer.flush()?;
            writer.get_ref().sync_all()?;
        }
        fs::rename(&tmp, self.dir.join(SNAPSHOT))?;
        sync_dir(&self.dir)?;
        self.reset_persisted_state(store, scalars, rest);
        Ok(())
    }

    fn reset_persisted_state(&mut self, store: &mut Store, scalars: [i64; 4], rest: String) {
        take_global_dirty(store);
        self.global_scalars = scalars;
        self.global_rest = rest;
        self.indices = store.indices.iter_mut().map(|(n, idx)| (n.clone(), persisted(idx))).collect();
    }

    fn compact(&mut self, store: &mut Store) -> io::Result<()> {
        let next = self.gen + 1;
        let journal = create_journal(&self.dir, next)?;
        // Keep both journals if the snapshot rename or directory sync fails.
        // The surviving snapshot determines the generation to replay.
        self.write_snapshot(store, next)?;
        self.gen = next;
        self.journal = journal;
        self.journal_bytes = 0;
        remove_stale_journals(&self.dir, next);
        Ok(())
    }
}

// ---- serialization -----------------------------------------------------------------

fn sorted_obj<T, F: Fn(&T) -> Value>(m: &HashMap<String, T>, f: F) -> Value {
    let mut keys: Vec<&String> = m.keys().collect();
    keys.sort();
    let mut out = Map::new();
    for k in keys {
        out.insert(k.clone(), f(&m[k]));
    }
    Value::Object(out)
}

/// Whether any global metadata container was mutably accessed; resets the marks.
fn take_global_dirty(store: &mut Store) -> bool {
    [
        store.cluster_persistent.take_dirty(),
        store.legacy_templates.take_dirty(),
        store.composable_templates.take_dirty(),
        store.component_templates.take_dirty(),
        store.data_streams.take_dirty(),
        store.pipelines.take_dirty(),
        store.search_pipelines.take_dirty(),
        store.scripts.take_dirty(),
    ]
    .contains(&true)
}

fn global_scalars(store: &Store) -> [i64; 4] {
    [store.counter, store.scroll_counter as i64, store.pit_counter as i64, store.state_version]
}

/// The global metadata record: `{"counter":..,"scroll_counter":..,"pit_counter":..,
/// "state_version":..,` followed by `rest` (see `global_rest`).
fn global_string(scalars: [i64; 4], rest: &str) -> String {
    format!(
        "{{\"counter\":{},\"scroll_counter\":{},\"pit_counter\":{},\"state_version\":{},{}",
        scalars[0], scalars[1] as u64, scalars[2] as u64, scalars[3], rest
    )
}

/// The global metadata after its scalar counters, serialized, without the opening brace.
fn global_rest(store: &Store) -> String {
    let obj = |m: &Map<String, Value>| Value::Object(m.clone());
    let mut streams: Vec<&DataStreamInfo> = store.data_streams.values().collect();
    streams.sort_by(|a, b| a.name.cmp(&b.name));
    let v = json!({
        "cluster_persistent": store.cluster_persistent,
        "legacy_templates": sorted_obj(&store.legacy_templates, obj),
        "composable_templates": sorted_obj(&store.composable_templates, obj),
        "component_templates": sorted_obj(&store.component_templates, obj),
        "data_streams": streams.iter().map(|d| json!({
            "name": d.name,
            "backing_indices": d.backing_indices,
            "generation": d.generation,
            "timestamp_field": d.timestamp_field,
            "template": d.template,
        })).collect::<Vec<_>>(),
        "pipelines": sorted_obj(&store.pipelines, obj),
        "search_pipelines": sorted_obj(&store.search_pipelines, obj),
        "scripts": sorted_obj(&store.scripts, obj),
    });
    let mut s = v.to_string();
    s.remove(0);
    s
}

fn index_meta(idx: &Index) -> Value {
    json!({
        "uuid": idx.uuid,
        "creation_date": idx.creation_date,
        "mappings": idx.mappings,
        "settings": idx.settings,
        "field_types": sorted_obj(&idx.field_types, |s| json!(s)),
        "closed": idx.closed,
        "aliases": idx.aliases,
        "mapping_version": idx.mapping_version,
        "data_stream": idx.data_stream,
        "verified": idx.verified,
        "force_merged": idx.force_merged,
    })
}

fn counters(idx: &Index) -> [i64; 4] {
    [idx.index_total, idx.delete_total, idx.deletes, idx.seg_gen]
}

/// Current state of one document id: the document, or its delete tombstone.
struct DocRecord<'a> {
    idx: &'a Index,
    id: &'a str,
    tagged: bool,
}

impl Serialize for DocRecord<'_> {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        let mut record = serializer.serialize_map(None)?;
        if self.tagged {
            record.serialize_entry("t", "doc")?;
            record.serialize_entry("i", &self.idx.name)?;
        }
        record.serialize_entry("id", self.id)?;
        if let Some(version) = self.idx.versions.get(self.id) {
            record.serialize_entry("v", version)?;
        }
        if let Some(seq_no) = self.idx.seq_nos.get(self.id) {
            record.serialize_entry("s", seq_no)?;
        }
        if let Some(doc) = self.idx.docs.get(self.id) {
            record.serialize_entry("src", doc)?;
            if let Some(raw) = self.idx.raw_sources.get(self.id) {
                match std::str::from_utf8(raw.as_ref()) {
                    Ok(source) => record.serialize_entry("raw", source)?,
                    Err(_) => record.serialize_entry("raw64", &base64::prelude::BASE64_STANDARD.encode(raw.as_ref()))?,
                }
            }
            if let Some(routing) = self.idx.routing.get(self.id) {
                record.serialize_entry("r", routing)?;
            }
        } else {
            record.serialize_entry("del", &true)?;
        }
        record.end()
    }
}

struct IndexRecord<'a> {
    idx: &'a Index,
    tagged: bool,
}

impl Serialize for IndexRecord<'_> {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        let idx = self.idx;
        let mut ids: HashSet<_> = idx.versions.keys().collect();
        ids.extend(idx.docs.keys());
        let mut ids: Vec<_> = ids.into_iter().collect();
        ids.sort_by_key(|id| idx.seq_nos.get(*id).copied().unwrap_or(-1));
        let docs: Vec<_> = ids.into_iter().map(|id| DocRecord { idx, id, tagged: false }).collect();

        let mut record = serializer.serialize_map(Some(if self.tagged { 6 } else { 5 }))?;
        record.serialize_entry("name", &idx.name)?;
        record.serialize_entry("meta", &index_meta(idx))?;
        record.serialize_entry("counters", &counters(idx))?;
        record.serialize_entry("order", &idx.order)?;
        record.serialize_entry("docs", &docs)?;
        if self.tagged {
            record.serialize_entry("t", "index")?;
        }
        record.end()
    }
}

// ---- replay ------------------------------------------------------------------------

fn str_of(v: &Value, k: &str) -> String {
    v.get(k).and_then(|x| x.as_str()).unwrap_or("").to_string()
}

fn map_of(v: &Value, k: &str) -> Map<String, Value> {
    v.get(k).and_then(|x| x.as_object()).cloned().unwrap_or_default()
}

fn obj_hash(v: &Value, k: &str) -> HashMap<String, Map<String, Value>> {
    map_of(v, k)
        .into_iter()
        .filter_map(|(n, x)| match x {
            Value::Object(m) => Some((n, m)),
            _ => None,
        })
        .collect()
}

fn apply_record(store: &mut Store, rec: &mut Value) {
    match rec.get("t").and_then(|t| t.as_str()).unwrap_or("") {
        "global" => {
            if let Some(g) = rec.get("v") {
                apply_global(store, g);
            }
        }
        "drop" => {
            store.indices.remove(&str_of(rec, "name"));
        }
        "index" => {
            apply_index(store, rec);
        }
        "meta" => {
            if let (Some(idx), Some(meta)) = (store.indices.get_mut(&str_of(rec, "name")), rec.get("meta")) {
                apply_meta(idx, meta);
            }
        }
        "counters" => {
            if let Some(idx) = store.indices.get_mut(&str_of(rec, "name")) {
                apply_counters(idx, rec.get("v"));
            }
        }
        "doc" => {
            let name = str_of(rec, "i");
            apply_doc(store, &name, rec, true);
        }
        _ => {}
    }
}

fn apply_global(store: &mut Store, g: &Value) {
    store.counter = g.get("counter").and_then(|v| v.as_i64()).unwrap_or(0);
    // ids of scrolls and PITs are never reused, although the contexts themselves die
    store.scroll_counter = g.get("scroll_counter").and_then(|v| v.as_u64()).unwrap_or(0);
    store.pit_counter = g.get("pit_counter").and_then(|v| v.as_u64()).unwrap_or(0);
    store.state_version = g.get("state_version").and_then(|v| v.as_i64()).unwrap_or(1);
    *store.cluster_persistent = map_of(g, "cluster_persistent");
    *store.legacy_templates = obj_hash(g, "legacy_templates");
    *store.composable_templates = obj_hash(g, "composable_templates");
    *store.component_templates = obj_hash(g, "component_templates");
    *store.pipelines = obj_hash(g, "pipelines");
    *store.search_pipelines = obj_hash(g, "search_pipelines");
    *store.scripts = obj_hash(g, "scripts");
    store.data_streams.clear();
    for d in g.get("data_streams").and_then(|v| v.as_array()).into_iter().flatten() {
        let info = DataStreamInfo {
            name: str_of(d, "name"),
            backing_indices: d
                .get("backing_indices")
                .and_then(|v| v.as_array())
                .map(|a| a.iter().filter_map(|x| x.as_str().map(String::from)).collect())
                .unwrap_or_default(),
            generation: d.get("generation").and_then(|v| v.as_i64()).unwrap_or(1),
            timestamp_field: str_of(d, "timestamp_field"),
            template: str_of(d, "template"),
        };
        store.data_streams.insert(info.name.clone(), info);
    }
}

fn apply_meta(idx: &mut Index, m: &Value) {
    idx.uuid = str_of(m, "uuid");
    idx.creation_date = m.get("creation_date").and_then(|v| v.as_i64()).unwrap_or(0);
    *idx.mappings = m.get("mappings").cloned().unwrap_or_else(|| Value::Object(Map::new()));
    *idx.settings = map_of(m, "settings");
    *idx.field_types = map_of(m, "field_types")
        .into_iter()
        .map(|(k, v)| (k, v.as_str().unwrap_or("").to_string()))
        .collect();
    idx.closed = m.get("closed").and_then(|v| v.as_bool()).unwrap_or(false);
    *idx.aliases = map_of(m, "aliases");
    idx.mapping_version = m.get("mapping_version").and_then(|v| v.as_i64()).unwrap_or(1);
    idx.data_stream = str_of(m, "data_stream");
    idx.verified = m.get("verified").and_then(|v| v.as_bool()).unwrap_or(false);
    idx.force_merged = m.get("force_merged").and_then(|v| v.as_bool()).unwrap_or(false);
}

fn apply_counters(idx: &mut Index, v: Option<&Value>) {
    let get = |i: usize| v.and_then(|a| a.get(i)).and_then(|x| x.as_i64()).unwrap_or(0);
    idx.index_total = get(0);
    idx.delete_total = get(1);
    idx.deletes = get(2);
    idx.seg_gen = get(3);
}

/// A full index record: replaces any index of that name.
fn apply_index(store: &mut Store, rec: &mut Value) {
    let name = str_of(rec, "name");
    let mut idx = Index::skeleton(&name);
    if let Some(m) = rec.get("meta") {
        apply_meta(&mut idx, m);
    }
    apply_counters(&mut idx, rec.get("counters"));
    idx.order = rec
        .get("order")
        .and_then(|v| v.as_array())
        .map(|a| a.iter().filter_map(|x| x.as_str().map(String::from)).collect())
        .unwrap_or_default();
    store.indices.insert(name.clone(), idx);
    for doc in rec.get_mut("docs").and_then(Value::as_array_mut).into_iter().flatten() {
        apply_doc(store, &name, doc, false);
    }
}

fn apply_doc(store: &mut Store, index: &str, d: &mut Value, track_order: bool) {
    let idx = match store.indices.get_mut(index) {
        Some(i) => i,
        None => return,
    };
    let id = str_of(d, "id");
    match d.get("v").and_then(|v| v.as_i64()) {
        Some(v) => idx.versions.insert(id.clone(), v),
        None => idx.versions.remove(&id),
    };
    match d.get("s").and_then(|v| v.as_i64()) {
        Some(s) => {
            idx.seq_nos.insert(id.clone(), s);
            if track_order && s >= idx.index_total {
                idx.index_total = s + 1;
            }
        }
        None => {
            idx.seq_nos.remove(&id);
        }
    }
    if d.get("del").and_then(|v| v.as_bool()) == Some(true) {
        idx.docs.remove(&id);
        idx.raw_sources.remove(&id);
        idx.routing.remove(&id);
        return;
    }
    if track_order && !idx.docs.contains_key(&id) {
        idx.order.push(id.clone());
    }
    let source = d.get_mut("src").map(Value::take).unwrap_or_else(|| Value::Object(Map::new()));
    idx.docs.insert(id.clone(), source);
    if let Some(Value::String(raw)) = d.get_mut("raw").map(Value::take) {
        idx.retain_raw_source(&id, raw.as_bytes());
    } else if let Some(raw) = d.get("raw64").and_then(|v| v.as_str()).and_then(|s| base64::prelude::BASE64_STANDARD.decode(s).ok()) {
        idx.retain_raw_source(&id, &raw);
    } else {
        idx.clear_raw_source(&id);
    }
    match d.get("r").and_then(|v| v.as_str()) {
        Some(r) => idx.routing.insert(id, r.to_string()),
        None => idx.routing.remove(&id),
    };
}

#[cfg(test)]
mod tests {
    use super::*;

    #[cfg(target_os = "linux")]
    fn persister_with_journal(journal: File) -> Persister {
        Persister {
            dir: std::env::temp_dir(),
            gen: 1,
            journal,
            journal_bytes: 0,
            global_scalars: [0; 4],
            global_rest: String::new(),
            indices: HashMap::new(),
            dirty_unsynced: false,
            failed: false,
            _lock: File::open("/dev/null").unwrap(),
        }
    }

    #[cfg(target_os = "linux")]
    #[test]
    fn journal_append_failure_disables_further_writes() {
        let mut p = persister_with_journal(File::open("/dev/null").unwrap());
        let mut store = Store::new();
        store.indices.insert("logs".into(), Index::skeleton("logs"));
        assert!(p.persist(&mut store).is_err());
        assert!(p.failed);
        assert_eq!(p.journal_bytes, 0);
        assert!(p.persist(&mut store).is_err());
        assert!(p.flush().is_err());
    }

    #[cfg(target_os = "linux")]
    #[test]
    fn journal_sync_failure_disables_further_writes() {
        // /dev/null accepts writes and rejects fdatasync on Linux.
        let journal = OpenOptions::new().write(true).open("/dev/null").unwrap();
        let mut p = persister_with_journal(journal);
        let mut store = Store::new();
        let scalars = global_scalars(&store);
        let rest = global_rest(&store);
        p.reset_persisted_state(&mut store, scalars, rest);
        let mut index = Index::skeleton("logs");
        index.settings.insert("index.translog.durability".into(), json!("async"));
        store.indices.insert("logs".into(), index);
        p.persist(&mut store).unwrap();
        assert!(p.journal_bytes > 0 && p.dirty_unsynced);
        assert!(p.flush().is_err());
        assert!(p.failed && p.dirty_unsynced);
        assert!(p.persist(&mut store).is_err());
    }

    #[test]
    fn async_durability_setting_detection() {
        let mut idx = Index::skeleton("logs");
        assert!(!index_async_durability(&idx));
        idx.settings
            .insert("index.translog.durability".to_string(), Value::String("REQUEST".to_string()));
        assert!(!index_async_durability(&idx));
        idx.settings
            .insert("index.translog.durability".to_string(), Value::String("async".to_string()));
        assert!(index_async_durability(&idx));
        idx.settings
            .insert("index.translog.durability".to_string(), Value::String("ASYNC".to_string()));
        assert!(index_async_durability(&idx));
    }
}
