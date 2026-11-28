# Kesiapan Pantau untuk Fitur Migrasi Antar Provider Cloud / On-Premise

Tanggal: 2026-11-28
Jenis: analisis read-only (tidak ada perubahan kode, tidak ada test yang dijalankan)

## Ringkasan

Pantau belum punya konsep migrasi. Model datanya hanya mengenal **Host** (alamat SSH, port, user, key). Tidak ada kolom provider, region, akun cloud, atau ID instance pada tabel `hosts` (`internal/store/db_migrate.go:39-97`). Jadi fitur migrasi harus dimulai dari pemodelan lokasi/provider. Namun pondasi lain sudah cukup kuat: inventaris via SSH, transfer file lintas host, snapshot terenkripsi, Terraform dengan 7 provider, Cloudflare DNS, Ansible, desired-state/drift, dan VPN lintas jaringan. Binary tunggal dengan SQLite tertanam juga memudahkan deployment on-prem.

## Aset yang sudah bisa dipakai

| Kebutuhan migrasi | Yang sudah ada | Lokasi |
|---|---|---|
| Inventaris server | Host dengan SSH, group, koordinat geo, `commission_date`, `bios_date`, `os_install_epoch`, `kube_cluster_id` | `internal/store/db_migrate.go` |
| Pindah data file antar host | Transfer piped `tar` tanpa spool ke disk, mode Verified dengan SHA256 end-to-end | `internal/transfer`, README fitur 4 |
| Backup / export konfigurasi | Snapshot terenkripsi AES-256-GCM + PBKDF2 100.000 iterasi, sync ke GitHub privat | `internal/snapshot/snapshot.go` |
| Provisioning di provider baru | Terraform workspace, run, state, policy, cost estimate; kredensial AWS, GCP, Azure, DigitalOcean, Hetzner, Cloudflare, Kubernetes | `internal/terraform/cloud*.go` |
| Verifikasi kredensial cloud | `VerifyCloud` untuk semua provider, termasuk AWS AssumeRole | `internal/terraform/cloudverify.go`, `cloud_resolve.go` |
| Cutover DNS | CRUD DNS record, purge cache, zone settings, tunnel Cloudflare | `internal/cloudflare/dns.go`, `tunnels.go` |
| Konfigurasi target | Ansible: playbook, inventory, adhoc, jadwal, fakta host | `internal/ansible/` |
| Paritas setelah migrasi | Desired state (container, service, port, disk, cron, backup, dll.) dan drift engine | CONTEXT.md, README fitur 2 |
| Konektivitas hybrid | VPN network (netbird, tailscale, wireguard, openvpn, netmaker), bound dial per interface | ADR 0077, `internal/vpnnet/` |
| Kredensial lintas environment | Vault secrets dengan versi, template, target, audit (ADR 0084) | `internal/vault/` |
| Bare-metal vs VM | Penilaian lifecycle sudah membedakan bare-metal (BIOS date) dan VM cloud (tanggal deploy OS) | README fitur 9 |
| Pemeriksaan hasil | Inspection run, probe diagnostik, network diagnostic | `internal/inspector/`, `internal/netdiag/` |
| Operasi on-prem | Single binary, SQLite tertanam, aset frontend dari `go:embed`, tanpa CDN | ADR 0002, ADR 0013 |
| Asisten AI | Tool agent dengan approval untuk setiap mutasi | ADR 0073 |

## Gap yang harus dibangun

1. **Model lokasi host.** Tambahkan konsep Environment/Location (provider, region, akun, instance ID, tipe on-prem atau cloud) dan kolom atau tabel terkait di `hosts`. Migrasi skema memakai `CREATE TABLE IF NOT EXISTS` dan `ALTER` idempotent.
2. **Entitas rencana migrasi.** Belum ada rencana, gelombang (wave), atau state machine. Usulan tahapan: `planned → provisioned → synced → verified → cutover → decommissioned`, dengan rollback di setiap tahap.
3. **Discovery read-only dari API cloud.** `VerifyCloud` hanya memeriksa kredensial. Belum ada daftar instance/VM dari API provider untuk dipetakan ke Host. Terraform state import (`ParseState`) hanya sebagian.
4. **Migrasi data layanan.** Transfer engine hanya untuk file dan folder. Belum ada dump/restore database (MySQL, PostgreSQL), volume Docker, atau sinkronisasi object storage. Klien S3 baru bisa `Check` dan `Upload`, belum bisa list, download, atau sync.
5. **Konversi image VM antar cloud** (AMI, GCE image, VHD, qcow2) belum ada. Ini biasanya perlu tooling eksternal.
6. **DNS non-Cloudflare.** Cutover hanya lewat Cloudflare. Route53, Azure DNS, atau DNS on-prem belum didukung.
7. **Validasi paritas lintas host.** Drift engine membandingkan Host dengan desired state-nya sendiri. Perbandingan langsung sumber vs target belum ditemukan saat analisis.

## Risiko dan catatan

- **Salinan kredensial.** Cloud Account dibuat dengan menyalin kredensial (salinan saat impor, bukan tautan), sehingga rotasi kredensial di satu tempat tidak otomatis berlaku di tempat lain. Migrasi perlu prosedur rotasi.
- **Operasi mutasi.** Migrasi memodifikasi banyak host. Setiap mutasi harus lewat Agent Approval atau langkah konfirmasi, dan fitur ini perlu mode dry-run.
- **Control plane Pantau sendiri.** Instance guard mencegah dua proses memakai database yang sama. Pemindahan Pantau sendiri (DB SQLite dan snapshot) harus dirancang tersendiri.
- **Akses SSH ke target.** Target harus bisa dijangkau lewat SSH, dan kredensial root atau sudo perlu di-provision. Ini bergantung pada jaringan (VPN atau IP publik) yang belum dimodelkan lintas provider.
- **Pantau tidak boleh terpapar publik** (README). Penempatan Pantau di cloud baru harus mengikuti aturan ini.

## Ruang lingkup yang sudah ditelusuri dan yang belum

- Ditelusuri: struktur paket, skema tabel `hosts`, daftar provider Terraform, paket snapshot, dokumen konteks jaringan dan ADR index, serta pencarian kata kunci migrasi di `docs/` dan `.scratch/`.
- Tidak ditemukan: ADR tentang migrasi cloud atau on-prem. Hasil pencarian `migrat` dan `provider` di ADR lebih banyak merujuk ke LLM provider dan migrasi skema SQLite.
- Belum ditelusuri: isi lengkap `internal/transfer`, `internal/vault`, dan logika perbandingan drift; `docs/user-guide.md`; `.scratch/` tentang kubernetes-ops dan vpn-networks; serta test coverage fitur terkait.

## Usulan urutan pembangunan

1. **Fase 1 (fondasi):** kolom lokasi/provider per host, discovery read-only dari API cloud (instance, VM, IP), dan tampilan inventaris per provider.
2. **Fase 2 (perencanaan):** entitas rencana migrasi dengan wave, checklist paritas berbasis desired state, dan dry-run.
3. **Fase 3 (eksekusi):** sinkronisasi data (file dan database), cutover DNS (Cloudflare dulu), verifikasi lewat inspection, dan rollback.
4. **Fase 4 (perluasan):** DNS non-Cloudflare, konversi image, dan sinkronisasi object storage.
