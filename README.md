# Bill Payment Principal Adapter (Go)

Implementasi layanan **Adapter Principal + Callback Handler** dan **Mock Principal** berbasis **Native Go (Standard Library)** dan **database relasional SQLite** untuk studi kasus integrasi pembayaran tagihan ke Principal secara lokal.

---

## 1. Arsitektur & Pilihan Teknis

```text
+-----------+   POST /payments              +-----------------------------+   POST /principal/payments   +------------------+
|  Channel  | ----------------------------> |  Adapter + Callback Server  | ---------------------------> |  Mock Principal  |
|  (Outlet) |   Authorization: Bearer       |       cmd/adapter (:8080)   |           (HTTP)             | cmd/mock-principal
|           |   Idempotency-Key             |                             | <--------------------------- |     (:8081)      |
+-----------+                               +--------------+--------------+   POST /callbacks/principal  +------------------+
                                                           |                    X-Signature (HMAC-SHA256)
                                                           v
                                            +-----------------------------+
                                            |   SQLite (WAL + IMMEDIATE)  |
                                            |   migrations/001_init.sql   |
                                            |   seed/seed.sql             |
                                            +-----------------------------+
```

- **Bahasa & HTTP:** Native Go (`net/http`, `database/sql`, `crypto/hmac`, `crypto/sha256`, `net/http/httptest`) tanpa web framework atau ORM agar batas transaksi DB, pembacaan raw body untuk verifikasi HMAC, dan error handling sepenuhnya eksplisit.
- **Database Relasional:** SQLite menggunakan driver pure-Go `modernc.org/sqlite` (zero CGO, tanpa setup daemon eksternal) dalam mode `WAL`, `busy_timeout=5000`, `foreign_keys=ON`, dan transaksi `BEGIN IMMEDIATE` (`_txlock=immediate`).
- **Concurrency Coordination:** `golang.org/x/sync/singleflight` untuk deduplikasi outbound HTTP call pada request paralel dengan `Idempotency-Key` yang sama.
- **Boundary Integrasi:** Adapter dan Callback berada dalam satu aplikasi (`cmd/adapter`), sedangkan komunikasi ke Mock Principal (`cmd/mock-principal`) seluruhnya melalui **HTTP** baik saat runtime maupun di automated tests.

---

## 2. Struktur Proyek

```text
.
├── cmd/
│   ├── adapter/main.go             # Server Adapter + Callback (:8080)
│   └── mock-principal/main.go      # Server Mock Principal mandiri (:8081)
├── internal/
│   ├── config/                     # Konfigurasi env & nilai default lokal
│   ├── crypto/                     # HMAC-SHA256 hex signer & constant-time verifier
│   ├── domain/                     # Entitas domain, status enum, sentinel errors
│   ├── repository/                 # SQLite opener (WAL/IMMEDIATE), migrasi, seed, query transaksional
│   ├── principalclient/            # HTTP client ke Mock Principal dengan strict timeout
│   ├── service/                    # PaymentService & CallbackService (idempotency, singleflight, state machine)
│   ├── handler/                    # Bearer auth middleware, POST /payments, POST /callbacks/principal
│   └── mockprincipal/              # Core thread-safe, HTTP handler, fault injection & stats API
├── migrations/
│   ├── 001_init.sql                # Skema database relasional & unique indexes
│   └── embed.go
├── seed/
│   ├── seed.sql                    # Seed data fiktif (1 outlet, 2 tagihan Rp60.000)
│   └── embed.go
├── tests/
│   ├── harness_test.go             # Harness isolated DB & real httptest server per skenario
│   └── scenarios_test.go           # 7 skenario automated tests wajib + concurrency race tests
├── Makefile
└── README.md
```

---

## 3. Skema Database & Seed Data

Skema lengkap tersedia di [migrations/001_init.sql](migrations/001_init.sql) dan data fiktif default di [seed/seed.sql](seed/seed.sql). Migrasi dan seed dijalankan secara otomatis & idempotent setiap kali `cmd/adapter` dijalankan (dan diisolasi per skenario pada automated tests).

### Tabel & Invarian Utama
- `outlets`: daftar outlet beserta `api_token` unik.
- `bills`: daftar tagihan milik outlet dengan `amount > 0` dan status `UNPAID` / `PAID`.
- `transactions`: menyimpan `id` (sekaligus `transactionId` dan `reference` ke Principal), `outlet_id`, `bill_id`, `idempotency_key`, `amount`, `status` (`PENDING` / `SUCCESS` / `FAILED`), serta `dispatch_status` (`INIT` / `DISPATCHED` / `TIMED_OUT`).
  - `UNIQUE (outlet_id, idempotency_key)` — mencegah pembuatan transaksi ganda untuk key yang sama dalam satu outlet.
  - `CREATE UNIQUE INDEX uq_transactions_active_bill ON transactions(bill_id) WHERE status IN ('PENDING', 'SUCCESS')` — menjamin satu `billId` hanya boleh memiliki satu transaksi aktif/diterima meskipun memakai `Idempotency-Key` baru.
- `transaction_status_history`: mencatat riwayat transisi status.
  - `CREATE UNIQUE INDEX uq_tx_single_final_transition ON transaction_status_history(transaction_id) WHERE to_status IN ('SUCCESS', 'FAILED')` — menjamin maksimal **1 transisi ke status final** di tingkat database.
- `callback_events`: audit trail seluruh callback bertanda tangan valid (`APPLIED`, `DUPLICATE_IGNORED`, `CONFLICT_RECORDED`).
- `transaction_conflicts`: mencatat status final yang bertentangan (mis. callback `FAILED` setelah transaksi `SUCCESS`) beserta `raw_payload` untuk ditinjau manual tanpa menimpa status final.

### Seed Data Default (`seed/seed.sql`)
- **Outlet:** `OUTLET-001` (`Authorization: Bearer token-outlet-001`)
- **Tagihan:** `BILL-001` (`60000`, `UNPAID`) dan `BILL-002` (`60000`, `UNPAID`)

---

## 4. Cara Menjalankan dari Awal (Device Baru / Belum Clone Repo)

Panduan ini disusun dengan asumsi komputer/device masih kosong (belum memiliki Git, Go, maupun source code lokal). **Tidak diperlukan Docker, PostgreSQL, atau MySQL** karena database relasional SQLite sudah tertanam (*embedded*) dan otomatis menjalankan migrasi serta seed data saat aplikasi dijalankan.

### 4.1 Instalasi Tools yang Diperlukan

| Tool | Sifat | Fungsi |
| :--- | :--- | :--- |
| **Git** | Wajib | Clone source code dari repository |
| **Go (1.25+)** | Wajib | Build, run server, dan jalankan test (`go.mod` menargetkan Go `1.26.0`; Go akan mengunduh toolchain secara otomatis bila diperlukan) |
| **C Compiler (`gcc` / Xcode CLT / MinGW)** | Disarankan | Diperlukan khusus untuk Go Race Detector (`go test -race`). Menjalankan aplikasi & `go test ./...` biasa tetap jalan tanpa C compiler |
| **`make`, `curl`, `openssl`** | Opsional | Shortcut command dan uji HTTP/HMAC manual (seluruh perintah tersedia versi `go` murni di bawah) |

#### Linux (Ubuntu / Debian)
```bash
# 1. Install git, gcc (untuk -race), make, curl, dan openssl
sudo apt-get update
sudo apt-get install -y git build-essential make curl openssl

# 2. Install Go (contoh Linux amd64; ganti versi/arsitektur sesuai device dari https://go.dev/dl/)
curl -LO https://go.dev/dl/go1.26.0.linux-amd64.tar.gz
sudo rm -rf /usr/local/go && sudo tar -C /usr/local -xzf go1.26.0.linux-amd64.tar.gz
echo 'export PATH=$PATH:/usr/local/go/bin' >> ~/.bashrc
source ~/.bashrc
```

#### macOS (Homebrew)
```bash
# Install Xcode Command Line Tools (menyediakan git, clang/gcc untuk -race, dan make)
xcode-select --install

# Install Go (jika belum punya Homebrew, install dari https://brew.sh)
brew install go
```

#### Windows (PowerShell + winget)
```powershell
winget install --id Git.Git -e
winget install --id GoLang.Go -e
# Opsional, khusus jika ingin menjalankan `go test -race` di Windows:
winget install --id BrechtSanders.WinLibs.POSIX.UCRT -e
```
*(Buka ulang terminal/PowerShell setelah instalasi agar `PATH` terbarui.)*

#### Verifikasi Instalasi Tools
```bash
git --version
go version
gcc --version   # opsional, untuk memastikan `go test -race` siap dipakai
```

### 4.2 Clone Repository & Unduh Dependensi
```bash
git clone https://github.com/allmsyh685/bms-takehometest.git
cd bms-takehometest

# Unduh modul Go (modernc.org/sqlite & golang.org/x/sync)
go mod download
```

### 4.3 Konfigurasi Environment Variables (Opsional)

Tanpa mengatur variabel apa pun, aplikasi langsung berjalan dengan nilai default lokal berikut:

| Variable | Default | Keterangan |
| :--- | :--- | :--- |
| `ADAPTER_PORT` | `8080` | Port HTTP Adapter + Callback |
| `MOCK_PRINCIPAL_PORT` | `8081` | Port HTTP Mock Principal |
| `PRINCIPAL_BASE_URL` | `http://localhost:8081` | Base URL Mock Principal yang dipanggil Adapter |
| `PRINCIPAL_TIMEOUT_MS` | `2000` | Timeout HTTP client dari Adapter ke Principal (ms) |
| `CALLBACK_BASE_URL` | `http://localhost:8080` | Base URL tujuan callback dari Mock Principal |
| `HMAC_SECRET` | `bimasakti-test-secret` | Secret HMAC-SHA256 untuk header `X-Signature` |
| `DB_PATH` | `adapter.db` | Lokasi file database SQLite lokal |

### 4.4 Langkah Menjalankan Aplikasi & Mock
1. **Terminal 1 — Jalankan Mock Principal (`:8081`):**
   ```bash
   go run ./cmd/mock-principal
   # atau jika make tersedia: make run-mock
   ```
2. **Terminal 2 — Jalankan Adapter + Callback (`:8080`):**
   *(Saat pertama jalan, `adapter.db` otomatis dibuat, tabel dimigrasi dari `migrations/001_init.sql`, dan seed data diisi dari `seed/seed.sql`.)*
   ```bash
   go run ./cmd/adapter
   # atau jika make tersedia: make run-adapter
   ```
3. **Verifikasi kedua server aktif (Terminal 3):**
   ```bash
   curl -s http://localhost:8081/health
   curl -s http://localhost:8080/health
   # Keduanya mengembalikan: {"status":"ok"}
   ```
4. **Reset database lokal (jika ingin mulai ulang dari seed bersih):**
   ```bash
   rm -f adapter.db adapter.db-wal adapter.db-shm
   # atau: make clean (Windows PowerShell: Remove-Item adapter.db* -ErrorAction SilentlyContinue)
   ```

---

## 5. Contoh Pengujian Manual (`curl`)

### 1. Kirim Payment (`Channel -> Adapter`)
```bash
# Payment valid -> 200 OK {"transactionId":"TRX-...","status":"PENDING"}
curl -i -X POST http://localhost:8080/payments \
  -H "Authorization: Bearer token-outlet-001" \
  -H "Idempotency-Key: pay-001" \
  -H "Content-Type: application/json" \
  -d '{"billId":"BILL-001","amount":60000}'

# Replay key & payload sama -> 200 OK dengan transactionId yang sama
curl -i -X POST http://localhost:8080/payments \
  -H "Authorization: Bearer token-outlet-001" \
  -H "Idempotency-Key: pay-001" \
  -H "Content-Type: application/json" \
  -d '{"billId":"BILL-001","amount":60000}'

# Key sama, payload berbeda -> 409 Conflict
curl -i -X POST http://localhost:8080/payments \
  -H "Authorization: Bearer token-outlet-001" \
  -H "Idempotency-Key: pay-001" \
  -H "Content-Type: application/json" \
  -d '{"billId":"BILL-002","amount":60000}'

# Tagihan sama, key berbeda -> 409 Conflict
curl -i -X POST http://localhost:8080/payments \
  -H "Authorization: Bearer token-outlet-001" \
  -H "Idempotency-Key: pay-002" \
  -H "Content-Type: application/json" \
  -d '{"billId":"BILL-001","amount":60000}'
```

### 2. Cek Statistik Mock Principal & Kirim Callback Bertanda Tangan
```bash
# Cek jumlah pembayaran yang diproses di Mock Principal
curl -s http://localhost:8081/principal/stats

# Kirim callback bertanda tangan HMAC-SHA256 melalui Mock Principal admin helper
curl -i -X POST http://localhost:8081/principal/admin/send-callback \
  -H "Content-Type: application/json" \
  -d '{"eventId":"EVT-001","reference":"TRX-GANTI-ID","status":"SUCCESS","amount":60000}'
```

Atau kirim langsung ke `POST /callbacks/principal` dengan `X-Signature` dari `openssl`:
```bash
BODY='{"eventId":"EVT-002","reference":"TRX-GANTI-ID","status":"FAILED","amount":60000}'
SIG=$(printf '%s' "$BODY" | openssl dgst -sha256 -hmac "bimasakti-test-secret" | awk '{print $2}')

curl -i -X POST http://localhost:8080/callbacks/principal \
  -H "Content-Type: application/json" \
  -H "X-Signature: $SIG" \
  -d "$BODY"
```

---

## 6. Cara Menjalankan Automated Tests & Demo Concurrency

### Menjalankan Seluruh Test (Unit + Integrasi + Race Detector)
```bash
# Jalankan seluruh paket 3x dengan Go race detector
make test-race
# atau: go test -race -count=3 ./...

# Jalankan khusus 7 skenario wajib dengan output detail
make test-scenarios
# atau: go test -race -v ./tests/...
```

### Perintah Demo Concurrency (Sesuai Syarat Demo)
```bash
# 1. Concurrency test untuk payment request (duplicate key + same bill different keys)
make demo-payment-concurrency
# atau tanpa make:
go test -race -v -run 'TestScenario1_IdempotencyKey_DuplicateAndConflict|TestScenario2_SameBill_DifferentKeys_Concurrent' ./tests/...

# 2. Concurrency test untuk callback (concurrent valid callbacks + duplicate callback)
make demo-callback-concurrency
# atau tanpa make:
go test -race -v -run 'TestScenario4_ConcurrentCallbacks_SameFinalStatus' ./tests/...
```
*(Catatan: jika device belum memasang C compiler/`gcc`, hapus flag `-race` untuk menjalankan test tanpa race detector.)*

### Pemetaan 7 Skenario Wajib ([tests/scenarios_test.go](tests/scenarios_test.go))
Setiap skenario menggunakan **file SQLite terpisah** di `t.TempDir()` dengan seed 1 outlet & 2 tagihan Rp60.000, real HTTP server (`httptest.NewServer`), serta memeriksa **status akhir transaksi**, **jumlah transisi ke status final**, dan **jumlah pembayaran yang diproses di mock**:

1. `TestScenario1_IdempotencyKey_DuplicateAndConflict` — 2 payment bersamaan dengan key & payload sama → `transactionId` sama & mock proses 1; reuse key untuk `BILL-002` atau nominal berbeda → `409 Conflict` tanpa transaksi baru.
2. `TestScenario2_SameBill_DifferentKeys_Concurrent` — 2 payment bersamaan untuk `BILL-001` dengan key berbeda → tepat 1 diterima (`200`), 1 ditolak (`409`), mock proses 1.
3. `TestScenario3_TimeoutAfterRecorded_RetrySameReference` — Mock mencatat `SUCCESS` sebelum Adapter timeout → status tetap `PENDING`; retry memakai `reference` awal → status menjadi `SUCCESS` (1 transisi final), mock proses tetap 1.
4. `TestScenario4_ConcurrentCallbacks_SameFinalStatus` — 2 callback `FAILED` valid bersamaan dengan `eventId` berbeda → keduanya `2xx`, status akhir `FAILED` dengan **tepat 1 transisi final**; duplicate callback berikutnya tetap `2xx` tanpa transisi baru.
5. `TestScenario5_CallbackArrivesBeforeHTTPResponse` — Response `PENDING` dari mock ditahan, callback `SUCCESS` masuk & diproses duluan, lalu `PENDING` dilepaskan belakangan → status tetap `SUCCESS` (1 transisi final).
6. `TestScenario6_InvalidAndConflictingCallbacks` — Signature salah (`401`), reference tak dikenal (`404`), dan amount berbeda (`400`) masing-masing ditolak tanpa mengubah `PENDING`; setelah `SUCCESS`, callback `FAILED` valid mempertahankan `SUCCESS` dan mencatat konflik di `transaction_conflicts`.
7. `TestScenario7_InvalidAmountOrToken` — Amount `0`, negatif, berbeda dari tagihan, dan token tidak valid ditolak; `0` transaksi di DB dan `0` request diteruskan ke Mock Principal.

---

## 7. Penjelasan Teknis: Bagaimana Idempotency Mencegah Duplicate Payment pada Concurrent Requests

Sistem menerapkan strategi **Defense in Depth** di tiga lapisan sekaligus sehingga duplicate payment mustahil terjadi walau banyak request masuk secara bersamaan:

### 1. Pemisahan 3 Tahap Tanpa Menahan DB Lock Saat HTTP Call
Alur `POST /payments` di [internal/service/payment_service.go](internal/service/payment_service.go) dipecah menjadi tiga tahap terpisah:
1. **Pre-Call DB Transaction (`BEGIN IMMEDIATE`):**
   - Mengecek `(outlet_id, idempotency_key)` **terlebih dahulu** (sebelum validasi kecocokan nominal tagihan, sehingga pemakaian ulang key dengan nominal berbeda tetap mengembalikan `409 Conflict`, bukan `422`).
   - Jika key sudah ada & payload sama → mengembalikan record transaksi eksisting tanpa membuat baris baru.
   - Jika key baru → memvalidasi tagihan & nominal, lalu menyimpan transaksi berstatus `PENDING` (`dispatch_status = INIT`) dan baris awal `transaction_status_history` **sebelum** memanggil Mock Principal, lalu langsung **COMMIT**.
2. **Outbound HTTP Call di Luar DB Transaction (`singleflight.Group`):**
   - Karena transaksi DB sudah di-commit, koneksi & write lock DB tidak pernah ditahan saat menunggu I/O jaringan. Ini mencegah deadlock apabila callback `SUCCESS` masuk sebelum HTTP response Principal selesai (Skenario 5).
   - `singleflight.Group` dengan key `transactionId` menggabungkan beberapa goroutine yang membawa `Idempotency-Key` identik secara bersamaan menjadi **tepat 1 outbound HTTP request** ke Mock Principal.
   - Jika terjadi timeout, `dispatch_status` diperbarui menjadi `TIMED_OUT` sementara `status` tetap `PENDING`. Saat client melakukan retry dengan `Idempotency-Key` yang sama, Adapter mengenali `dispatch_status == TIMED_OUT` dan memanggil ulang Principal dengan **`reference` awal yang sama**. Jika sudah `DISPATCHED` atau final, replay langsung dikembalikan dari DB tanpa memanggil Principal lagi.
3. **Post-Call DB Transaction (`BEGIN IMMEDIATE`):**
   - Membaca ulang status terkini di DB sebelum memperbarui status agar response `PENDING` yang terlambat tidak pernah menimpa status final (`SUCCESS`/`FAILED`).

### 2. Database Constraints sebagai Sumber Kebenaran Akhir
- **`UNIQUE (outlet_id, idempotency_key)`**: mencegah duplikasi transaksi untuk key yang sama saat request masuk paralel.
- **Partial Unique Index `uq_transactions_active_bill`** (`ON transactions(bill_id) WHERE status IN ('PENDING', 'SUCCESS')`): mencegah dua request paralel dengan **key berbeda** membuat dua transaksi untuk tagihan yang sama — tepat satu yang lolos, lainnya otomatis mendapat `409 Conflict`.
- **Partial Unique Index `uq_tx_single_final_transition`** (`ON transaction_status_history(transaction_id) WHERE to_status IN ('SUCCESS', 'FAILED')`): menjamin secara matematis sebuah transaksi hanya dapat mengalami **tepat 1 transisi ke status final**, bahkan ketika beberapa callback valid datang serentak.

### 3. Proteksi di Sisi Mock Principal & Callback
- **Mock Principal** menjaga peta `reference -> PaymentRecord` di bawah `sync.Mutex`: request ulang dengan `reference` dan payload yang sama mengembalikan status tercatat tanpa menambah `processedCount`, sedangkan `reference` sama dengan payload berbeda ditolak `409 Conflict`.
- **Callback Handler** memverifikasi `X-Signature` (HMAC-SHA256 hex atas **raw HTTP body**) menggunakan perbandingan constant-time (`hmac.Equal`) sebelum menyentuh database. Transisi status, penulisan `transaction_status_history`, pembaruan status tagihan (`PAID`), dan pencatatan konflik dilakukan atomik dalam satu transaksi DB. Status final bersifat **immutable**: duplicate callback valid mengembalikan `200 OK` tanpa transisi baru, dan status final bertentangan dicatat ke `transaction_conflicts` untuk rekonsiliasi manual.

