# Penguatan migrasi: K1 (keamanan dan integritas) dan K2 (UI dan E2E)

Tanggal: 2026-11-28
Cakupan: penutupan celah dari Milestone 1–3 sebelum uji staging.

## K1: keamanan eksekusi dan integritas state

- **Password DB keluar dari argv dan environment.** Setiap host menerima file kredensial sementara (`mktemp` di `/dev/shm`, fallback `/tmp`, `umask 077`, 0600). Isi file dikirim lewat stdin ke `cat > file`. Perintah hanya menyebut path, dan `trap ... EXIT INT TERM` menghapus file. Format: `PGPASSFILE` (`host:port:db:user:password`, escape `\` dan `:`), dan `--defaults-extra-file` dengan `[client] password="..."` untuk MySQL/MariaDB.
- **Pre-flight dry run** memberi peringatan jika database target sudah berisi tabel.
- **Cutover hanya ke target item sendiri** (`target_host` atau `target_ref`). Alamat link-local `169.254.0.0/16` ditolak dengan 400.
- **Urutan cutover aman.** Status dan prasyarat diperiksa ulang sebelum Cloudflare dipanggil, dan item dikunci selama cutover. Jika perpindahan status gagal setelah DNS berubah, record dikembalikan otomatis dan respons menyatakannya.
- **Anti-stale parity.** `last_parity_json` menyimpan waktu inspeksi kedua host (`none` jika belum pernah diinspeksi). `synced` ditolak jika host diinspeksi setelah pengecekan.
- **Referensi menggantung.** Transisi maju ditolak jika host, workspace, atau playbook yang dirujuk sudah tidak ada. Item menampilkan `missing_reference`, dan host menampilkan `missing_cloud_account`.

## K2: UI, grouping, dan E2E

- **Board:** tombol Cutover DNS dan Rollback DNS dengan pratinjau dry run, konfirmasi, lalu eksekusi. Peringatan parity basi dan referensi hilang di kartu item. Blocker yang dikenal diterjemahkan (EN/ID), sisanya tampil apa adanya dari server.
- **Hosts:** mode pengelompokan "By Provider / Location" di toolbar. Badge lokasi, environment, instance, dan peringatan akun cloud yang terhapus di detail host.
- **E2E:** `e2e/tests/migration-operations.e2e.ts` (tiga test: drawer Sync, temuan parity dengan peringatan, alur DNS) dan `e2e/tests/migration-wave.e2e.ts` lulus.

## Verifikasi

- `make check` exit 0 setelah K1 dan K2.
- `node --check` lulus untuk semua file JS yang diubah.
- E2E migrasi: 4 test lulus.

## Keterbatasan yang tersisa

- Parameter kredensial lewat stdin masih terlihat oleh proses shell remote yang menulis file, dan file hanya dibersihkan oleh trap. Jika sesi SSH putus sebelum trap berjalan, file bisa tertinggal di `/dev/shm` (0600).
- Format quoting `password="..."` pada option file MySQL tidak tercakup dalam kutipan dokumentasi yang diterima Context7; aturan escape diterapkan berdasarkan konvensi option file.
- Dokumentasi PostgreSQL dan MySQL diverifikasi lewat Context7 (`PGPASSFILE` format, izin 0600, dan posisi `--defaults-extra-file`).
- Pengelompokan Provider/Location memakai mekanisme grup yang sudah ada (divider yang bisa dilipat di grid). Mode lain di grid dan list tidak berubah, dan tidak ada layout baru.
- Pesan server (alasan, checklist, sebagian blocker) masih berbahasa Inggris. Hanya blocker yang dikenal yang diterjemahkan di UI.
- Tidak ada uji terhadap PostgreSQL, MySQL, Docker, GCS, S3, atau Cloudflare sungguhan. Semua uji memakai fake dan mock.
- Cutover live dan rollback DNS hanya diuji dengan mock Cloudflare; E2E hanya memakai route stub.
