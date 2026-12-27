// ── Torrent state ────────────────────────────────────────────────────

export const TorrentState = {
  Downloading: 1,
  PendingDownloading: 2,
  Seeding: 3,
  Checking: 4,
  Stopped: 5,
  Moving: 6,
  Error: 7,
} as const;

// ── Domain types ─────────────────────────────────────────────────────

/** Summary of a single torrent returned by `torrent.list`. */
export interface Torrent {
  hash: string;
  name: string;
  state: number;
  comment: string;
  directory_base: string;
  message: string;
  tracker_errors: Record<string, string>;
  tags: string[];
  custom: Record<string, string>;
  download_rate: number;
  download_total: number;
  upload_rate: number;
  upload_total: number;
  connection_count: number;
  completed: number;
  total_length: number;
  selected_size: number;
  add_at: number;
  completed_at: number;
  corrupted: number;
  private: boolean;
  total_seeding: number;
  total_downloading: number;
  connected_seeding: number;
  connected_downloading: number;
  seed_ratio_limit?: number;
  seed_time_limit_sec?: number;
  seed_idle_limit_sec?: number;
  seed_limit_action?: string;
}

/** Global transfer rates and totals. */
export interface TransferSummary {
  download_rate: number;
  download_total: number;
  upload_rate: number;
  upload_total: number;
  connection_count: number;
}

/** A single file inside a torrent. */
export interface TorrentFile {
  path: string[];
  index: number;
  progress: number;
  size: number;
}

/** A connected peer. */
export interface Peer {
  address: string;
  client: string;
  progress: number;
  download_rate: number;
  upload_rate: number;
  is_incoming: boolean;
  encrypted: boolean;
}

/** A tracker entry. */
export interface Tracker {
  url: string;
  message: string;
  tier: number;
}

/** Basic torrent metadata from `torrent.get`. */
export interface TorrentInfo {
  name: string;
  tags: string[];
  custom: Record<string, string>;
  comment?: string;
}

// ── Response wrappers ────────────────────────────────────────────────

export interface TorrentList {
  torrents: Torrent[];
}

export interface TorrentFiles {
  files: TorrentFile[];
}

export interface TorrentPeers {
  peers: Peer[];
}

export interface TorrentTrackers {
  trackers: Tracker[];
}

export interface AddTorrentResult {
  info_hash: string;
}

// ── Request types ────────────────────────────────────────────────────

export interface AddTorrentParams {
  /** Base64-encoded torrent file content. */
  torrent_file: string;
  /** Base download directory. If omitted the global default is used. */
  download_dir?: string;
  /** Tags to attach to the torrent. */
  tags?: string[];
  /** Custom key-value metadata. */
  custom?: Record<string, string>;
  /** Indices of files to download. Omit or empty to download all. */
  selected_files?: number[];
  /** When true, the torrent name is not appended to `download_dir`. */
  is_base_dir?: boolean;
  /** When true, skip piece hash check and only verify file sizes. */
  skip_hash_check?: boolean;
}

export interface InfoHashParams {
  /** 40-character lowercase hex-encoded SHA-1 info hash. */
  info_hash: string;
}

export interface RemoveTorrentParams extends InfoHashParams {
  /** When true, also delete downloaded data files from disk. */
  delete_data?: boolean;
}

export interface MoveTorrentParams extends InfoHashParams {
  /** New base directory for the torrent data. */
  target_base_path: string;
}

export interface TagsParams extends InfoHashParams {
  tags: string[];
}

export interface SetCommentParams extends InfoHashParams {
  /** Local comment override; an empty string clears the override. */
  comment: string;
}

export interface SetFilePriorityParams extends InfoHashParams {
  file_ids: number[];
  /** 0 = skip (do not download), 1 = normal (download). */
  priority: number;
}

export interface SpeedLimitParams extends InfoHashParams {
  /** Speed limit in bytes/s. 0 or negative = unlimited. */
  limit: number;
}

export interface SetQueueWeightParams extends InfoHashParams {
  /** Queue priority weight. Higher weight = higher priority. */
  weight: number;
}

export interface SetSeedingLimitsParams extends InfoHashParams {
  /** Per-torrent ratio override (0 disables ratio limit). Omit to keep current override. */
  seed_ratio_limit?: number;
  /** Per-torrent seed time override in seconds (0 disables). Omit to keep current override. */
  seed_time_limit_sec?: number;
  /** Per-torrent idle (no uploaded bytes) time override in seconds (0 disables). Omit to keep current override. */
  seed_idle_limit_sec?: number;
  /** Per-torrent action override: 'stop' pauses seeding, 'remove' removes the task keeping data files. */
  seed_limit_action?: 'stop' | 'remove';
  /** When true, clear all overrides back to global config before applying non-omitted fields. */
  clear?: boolean;
}

export interface GlobalSpeedLimitParams {
  /** Speed limit in bytes/s. 0 or negative = unlimited. */
  limit: number;
}

export interface SetDownloadSlotsParams {
  /** Max concurrent actively-downloading torrents. 0 = unlimited. */
  slots: number;
}

export interface GetDownloadSlotsResult {
  slots: number;
}

export interface SetSlowDownloadSpeedThresholdParams {
  /** Speed in bytes/s below which a download does not consume a slot. 0 = disabled. */
  threshold: number;
}

export interface GetSlowDownloadSpeedThresholdResult {
  threshold: number;
}

export interface SetTorrentConnectionLimitParams {
  /** Max connections per torrent. */
  limit: number;
}

export interface GetTorrentConnectionLimitResult {
  limit: number;
}

/** Response for client.get_transfer_config. */
export interface TransferConfig {
  download_limit: number;
  upload_limit: number;
}

export interface ListTorrentParams {
  /** Custom keys to include in the response. Omit for all keys. */
  keys?: string[];
}

export interface AddTrackerParams extends InfoHashParams {
  url: string;
  /** Tier index. Appends to a new tier if out of range. Default 0. */
  tier?: number;
}

export interface RemoveTrackerParams extends InfoHashParams {
  url: string;
}

export interface ReplaceTrackersParams extends InfoHashParams {
  /** Map of old tracker URL → new tracker URL. */
  replacements: Record<string, string>;
}

export interface SetCustomParams extends InfoHashParams {
  key: string;
  value: string;
}

export interface UpdateCustomParams extends InfoHashParams {
  custom: Record<string, string>;
}

export interface DelCustomParams extends InfoHashParams {
  key: string;
}

/** Parameters for client.set_recheck_on_complete. */
export interface SetRecheckOnCompleteParams {
  /** Whether to recheck all pieces on download completion. */
  enabled: boolean;
}

/** Response for client.get_recheck_on_complete. */
export interface GetRecheckOnCompleteResult {
  enabled: boolean;
}
