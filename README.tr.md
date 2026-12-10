<div align="center">

# Chokepoint

**Go ile HTTP katmanından başlayarak yazılmış bir ters vekil sunucu (reverse proxy), hız sınırlayıcı ve yük üreteci: tek bir panodan trafiği kısmak, bozmak ve yeniden oynatmak, bir servisin tam olarak nerede çöktüğünü göstermek için.**

[English](README.md) | Türkçe

[![CI](https://github.com/ayberkaarda/Chokepoint/actions/workflows/ci.yml/badge.svg)](https://github.com/ayberkaarda/Chokepoint/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

<img src="docs/images/design/01-traffic-wall.png" alt="Chokepoint trafik duvarının tasarım maketi: her rota için canlı istek hızı grafiği, durum kodu dağılımı ve p50/p95/p99 gecikme çizgileri" width="900">

</div>

> **Yayın öncesi.** P0 (iskelet), P1 (iletim çekirdeği), P2 (sınırlayıcılar ve devre kesici), P3 (istatistik ve yönetim), P4 (yakalama ve yeniden oynatma) ve P5 (hata enjeksiyonu ve yük üreteci) fazları tamamlandı: Go modülü, Next.js pano kabuğu, demo upstream servisleri ve gözlemlenebilirlik yığınıyla Docker Compose ortamı, CI, vekilin yönlendirme, upstream havuzları, zaman aşımları, akış, WebSocket geçişi ve düzgün kapanış içeren kendi iletim döngüsü, rota başına hız sınırlama ve devre kesme, rota başına gecikme istatistikleri, sürümlü, sıcak yenilenen kurallarıyla yönetim API'si süzme, düzenleyip yeniden oynatma ve yanıt farkıyla yakalama, kurala bağlı hata enjeksiyonu ve koordineli ihmali (coordinated omission) düzelten raporlarla yük koşuları. Aşağıda mod ya da özellik olarak anlatılan geri kalan her şey fazlara göre planlanmıştır ve henüz yazılmadı. Görseller tasarım maketidir. Bkz. [Proje durumu](#proje-durumu).

**Göz atmaya değer:**

- **`httputil.ReverseProxy` değil, kendi iletim döngüsü.** Çekirdek yol doğrudan `net/http` üzerine yazılıyor: bağlantı havuzu ve zaman aşımlarıyla ayarlanmış bir upstream transport'u, hop-by-hop başlıkların temizlenmesi, `X-Forwarded-*`, akış hâlinde gövdeler ve düz `func(Handler) Handler` biçiminde ara katmanlar; böylece bir isteğin her adımı görünür ve ölçülebilir olur ([ADR-0001](docs/adr/0001-own-forwarding-loop.md)).
- **Tek Redis gidiş-dönüşünde dağıtık hız sınırı.** Paylaşılan sınırlayıcı, önceki pencereyi ağırlıklandıran bir kayan pencere sayacıdır ve tek bir Lua betiği olarak çalışır; böylece birden fazla vekil kopyası, oku-değiştir-yaz yarışı olmadan tek bir sınırı paylaşabilir. Yerel durum için atomik işlemlerle kilitsiz bir token bucket var.
- **Hiçbir isteği düşürmeden kural yenileme.** Kural değişikliği doğrulanır, değişmez bir anlık görüntüye derlenir ve eskisinin yerine bütün olarak bir `atomic.Pointer` arkasında geçer: yoldaki istekler başladıkları sürümle biter, yeni istekler yenisini görür.
- **Ham örnek tutmadan yüzdelikler.** Her rota birer saniyelik histogramlardan oluşan bir halka tutar; bunlar 1 dakikalık ve 5 dakikalık pencerelerde birleşir. Böylece p50/p95/p99 yüksek istek hızlarında da ucuz kalır ve pano her saniye taze bir görüntü alır.
- **Yalan söylemeyen yük rakamları.** Açık modelli yük üreteci her isteği planlanan anında gönderir ve gecikmeyi bu planlanan başlangıçtan ölçer; bu da coordinated omission hatasını düzeltir. Yanında sabit eşzamanlılıklı kapalı model ve rampa profilleri bulunur.
- **Sır sızdırmayan yakalamalar.** Yakalama noktası istek/yanıt çiftlerini sınırlı bir bellek içi halkada tutar; gövde boyutu sınırı ve bir maskeleme listesi (`Authorization`, `Cookie`) her şey saklanmadan önce uygulanır.

## Demo

Kayıt P6'da gelecek.

## Özellikler

Üç mod da tek bir vekil çekirdeğini ve tek bir panoyu paylaşır. Altlarındaki iletim çekirdeği yazıldı (P1); ağ geçidi özellikleri (P2, P3), inceleme modu (P4) ve kaos/yük motoru (P5) yazıldı, pano görünümleri P6'da gelecek; her parçayı hangi fazın getireceği [Proje durumu](#proje-durumu) bölümünde yazıyor.

- **Ağ geçidi (Gateway) modu.** Yazıldı: yol segmenti sınırlarında eşleşen en uzun önekle yönlendirme (`/orders`, `/orders/1` ile eşleşir, `/orderszzz` ile eşleşmez) ve isteğe bağlı metotlar, bir upstream'in uç noktaları arasında sıralı dağıtım (round-robin), rota başına upstream hareketsizlik zaman aşımı (`504`) ve istek gövdesi boşta kalma zaman aşımı (`408`), nokta segmentli yolların `400` ile reddi, akış hâlinde ve parçalı (chunked) yanıtlar, WebSocket geçişi ve kapanışta düzgün boşaltma; kilitsiz yerel token bucket ya da tüm kopyaların paylaştığı Redis kayan penceresiyle, rota, istemci IP'si ya da başlık başına anahtarlanan hız sınırlama (`Retry-After` ve `X-RateLimit-*` ile `429`; Redis erişilemezse her kopya sınırı kendi içinde uygular); rota başına devre kesici (kapalı, açık, deneme kotalı yarı açık; açıkken `Retry-After` ile `503`, upstream'e gidilmez). Rota başına canlı istatistikler (istek hızı, 5xx oranı, saniyelik histogramlardan p50/p95/p99) REST ve saniyede bir çerçeve gönderen WebSocket üzerinden; yönetim API'siyle yeniden başlatmadan ve hiçbir isteği düşürmeden çalışma anında değiştirilen, geçmişi, geri alması ve iyimser eşzamanlılık denetimi olan sürümlü kurallar ([API](docs/api.md)); rota başına bir bütçeyle sınırlanan yeniden denemeler (başarılı isteklerin bir payı artı küçük bir yedek, böylece arızalı bir upstream'e istek yağmaz) ve rotanın p95 gecikmesinden sonra gönderilen yedek (hedged) istekler, birkaç yüzde ek yükle kuyruk gecikmesini düşürür ([API](docs/api.md#retries-and-hedging), [ADR-0008](docs/adr/0008-retry-budgets-and-hedging.md), [sonuçlar ve kuyruk gecikmesi grafiği](docs/benchmarks/m7-hedging.md), [grafik](docs/benchmarks/m7-hedging.svg); canlı pano grafiği P6'da gelir).
- **İnceleme (Inspect) modu.** Yazıldı: istek/yanıt çiftlerinin yakalanması (sınırlı bellek içi halka, isteğe bağlı SQLite, sınırlanmış gövdeler, maskelenen kimlik bilgisi başlıkları, akış davranışı değişmeden), yakalananlar üzerinde bir süzgeç dili (rota, yol, metot, ana makine, upstream, durum ya da durum sınıfı, eşiğin üstünde gecikme, metin araması, olumsuzlama), yakalanan bir isteğin vekilin kendi zinciri üzerinden düzenlenip yeniden oynatılması (metot, yol, sorgu, başlıklar, gövde) ve iki yanıtın farkı: durum, başlıklar ve gövde için JSON işaretçisi yollarıyla yapısal JSON farkı ya da satır farkı ([API](docs/api.md#captures), [ADR-0005](docs/adr/0005-capture-and-replay.md)).
- **Kaos/Yük (Chaos/Load) modu.** Yazıldı: kurala bağlı hata enjeksiyonu (gecikme, hata durumu, bağlantı düşürme; her biri bir olasılıkla), açık ve kapalı modeller ve rampalarla bir hedefe yük koşuları, ve istek hızını, hata oranını ve zaman içindeki gecikme dağılımını gösteren, p99'un SLO'yu aştığı noktayı ve kırılma noktasını (başarılı yanıt hızının sunulan hıza göre büküldüğü dirsek ve SLO içinde sürdürülebilen en yüksek hız, [ADR-0007](docs/adr/0007-breaking-point-detection.md)) işaretleyen bir koşu raporu; gecikme her isteğin planlanan gönderim anından ölçülür ([ADR-0006](docs/adr/0006-coordinated-omission.md)), koşular [yönetim API'si](docs/api.md#load-runs) üzerinden başlatılır, izlenir, durdurulur ve yan yana karşılaştırılır (JSON ya da satır içi grafikli, kendi içinde tam bir HTML raporu). Yük koşularının pano görünümü P6'da gelecek.

## Mimari

```mermaid
flowchart LR
  subgraph Clients
    APP["Client traffic"]
    LG["Load generator<br/>(Go, in-process or worker)"]
  end
  subgraph Proxy["Chokepoint proxy (Go)"]
    L["Listener<br/>HTTP/1.1"]
    subgraph Chain["Middleware chain"]
      RT["Router"]
      RL["Rate limiter"]
      CB["Circuit breaker"]
      FI["Fault injector<br/>delay, error, drop"]
      CAP["Capture tap"]
    end
    UP["Upstream pool<br/>keep-alive, timeouts"]
    STATS["Stats engine<br/>histograms per route, 1s buckets"]
    CFG["Config store<br/>atomic.Pointer snapshot"]
  end
  REDIS[("Redis<br/>shared limiter state")]
  CS[("Capture store<br/>ring + SQLite")]
  ADMIN["Admin API<br/>REST + WebSocket"]
  UI["Dashboard (Next.js)"]
  SVC["Demo upstream services<br/>(healthy, slow, flaky, degrading)"]
  OTEL["OTel → Prometheus / Tempo / Grafana"]

  APP --> L
  LG --> L
  L --> RT --> RL --> CB --> FI --> UP --> SVC
  UP --> CAP --> CS
  RL <--> REDIS
  Chain --> STATS
  ADMIN --> CFG
  CFG -. "hot reload" .-> Chain
  STATS -- "1s snapshots" --> ADMIN
  CS --> ADMIN
  ADMIN <-- WS --> UI
  ADMIN --> LG
  Proxy -.-> OTEL
```

Bir istek zinciri bu sırayla geçer: rota eşleme, hız sınırı, devre kesici, yakalama, hata enjeksiyonu, upstream (yakalama hata enjeksiyonundan önce gelir, böylece enjekte edilen yanıtlar da kaydedilir). Yönetim API'si bir kural değişikliğini doğrular, derler ve yapılandırma işaretçisini değiştirir; istatistik motoru saniyelik görüntüyü yönetim API'si üzerinden WebSocket ile panoya iter. Yenilenen bir kuralla isteğin akış diyagramı, paket düzeni, kural modeli ve temel mühendislik problemleri [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) dosyasında.

## Tasarım önizlemesi

Bunlar planlanan panonun tasarım maketleridir; fazlar tamamlandıkça yerlerini gerçek ekran görüntüleri alacak.

### Trafik duvarı

Her rota için canlı istek hızı grafiği, durum kodu dağılımı ve p50/p95/p99 çizgilerini taşıyan bir kart.

<img src="docs/images/design/01-traffic-wall.png" alt="Trafik duvarı maketi" width="900">

### Rota ayrıntısı

Tek bir rotanın kayan pencere üzerindeki gecikme histogramı, sınırlayıcı ve devre kesici durumuyla birlikte.

<img src="docs/images/design/02-route-detail.png" alt="Rota ayrıntısı maketi" width="900">

### Kural düzenleyici

Sürümlü kural kümesi JSON şemasına karşı düzenlenir ve atomik değişimden önce doğrulanır.

<img src="docs/images/design/03-rule-editor.png" alt="Kural düzenleyici maketi" width="900">

### Yakalama gezgini

Rota, durum, gecikme ve metin üzerinde çalışan bir süzgeç diliyle yakalanmış istek/yanıt çiftleri.

<img src="docs/images/design/04-capture-explorer.png" alt="Yakalama gezgini maketi" width="900">

### Yeniden oynatma ve fark

Yakalanan bir istek düzenlenip yeniden oynatılır; özgün ve yeni yanıtın JSON farkı gösterilir.

<img src="docs/images/design/05-replay-diff.png" alt="Yeniden oynatma ve fark maketi" width="900">

### Yük koşusu

Bozulan upstream'e karşı bir rampa: zaman içinde istek hızı, hata oranı ve p99, p99'un SLO'yu aştığı noktayla birlikte.

<img src="docs/images/design/06-load-run.png" alt="Yük koşusu maketi" width="900">

## Teknoloji yığını

| Bileşen | Yol | Yığın |
|---|---|---|
| engine | [`engine`](engine) | Go 1.24 modülü: `cmd/chokepoint` (vekil veri düzlemi ve yönetim API'si) ve `cmd/upstream` (`healthy`, `slow`, `flaky` ve `degrading` modlarıyla demo upstream); `log/slog` ile JSON loglar, OTLP/HTTP üzerinden OpenTelemetry |
| web | [`web`](web) | Next.js (App Router, standalone çıktı), katı TypeScript, pnpm, ESLint, Prettier, Vitest |
| deploy | [`deploy`](deploy) | Docker Compose: vekil, Redis, dört demo upstream, web, OpenTelemetry Collector, Prometheus, Tempo, hazır panolarıyla Grafana |
| CI | [`.github/workflows`](.github/workflows) | GitHub Actions: engine, web, imaj derleme ve Compose duman testi işleri |

## Hızlı başlangıç

Gereksinim: Compose v2 ile Docker. Makinede başka hiçbir şey gerekmez, harici API anahtarı da gerekmez.

```sh
git clone https://github.com/ayberkaarda/Chokepoint.git
cd Chokepoint
docker compose -f deploy/docker-compose.yml up --build
```

Her servisin bir sağlık kontrolü vardır ve bağımlı servisler, bağımlılıkları sağlıklı olana kadar bekler. Veri düzlemi (`:8080`) her isteği [`deploy/chokepoint/rules.yaml`](deploy/chokepoint/rules.yaml) dosyasına göre, segment sınırlarında eşleşen en uzun yol önekine sahip rotaya yönlendirir: `/orders` → `upstream-healthy`, `/search` → `upstream-slow`, `/payments` → `upstream-flaky` (yanıtların yaklaşık %20'si bilerek `500`), `/reports` → `upstream-degrading`, geri kalan her şey → `upstream-healthy`. Hız sınırları ve devre kesiciler uygulanır: `/limited` istemci IP'si başına 10 sn'de beş isteği kabul eder (altıncısı `429` alır), `/payments` rotasının devre kesicisi sürekli trafik altında açılır ve denemeleri başarılı olana kadar `503` döner. Kurallardaki hata enjeksiyonları uygulanır (`delay`, `status`, `drop`; kural dosyasındaki açıklamalara bakın) ve yönetim API'sindeki `POST /loadgen/runs` bir rotaya yük uygular, örneğin `scripts/demo-p5.sh` ile `/reports` üzerinde bir rampa.

| Servis (Compose adı) | Makine portu | Sağlık kontrolü |
|---|---|---|
| `proxy` veri düzlemi | 8080 | Yönetim portunda `GET /healthz` |
| `proxy` yönetim API'si ([başvuru](docs/api.md)), yalnızca loopback | 8081 | `GET /healthz` → 200 `{"status":"ok"}` |
| `upstream-healthy` | 9001 | `GET /healthz` |
| `upstream-slow` | 9002 | `GET /healthz` |
| `upstream-flaky` | 9003 | `GET /healthz` |
| `upstream-degrading` | 9004 | `GET /healthz` |
| `redis` | 6379 | `redis-cli ping` |
| `web` (pano) | 3000 | `GET /api/health` → 200 |
| `otel-collector` | 4317 (gRPC), 4318 (HTTP), 13133 (sağlık) | `GET :13133/` |
| `prometheus` | 9090 | `GET /-/ready` |
| `tempo` | 3200 | `GET /ready` |
| `grafana` | 3001 (konteyner içinde 3000) | `GET /api/health` |

Ardından panoyu (P0'da bir yer tutucu sayfa) <http://localhost:3000> adresinde, Grafana'yı <http://localhost:3001> adresinde açın ve vekil üzerinden bir istek gönderin:

```sh
curl -i http://localhost:8080/
scripts/smoke.sh   # tüm sağlık uç noktalarını ve bir vekil isteğini kontrol eder
```

## Kaynaktan derleme

Gereksinimler: Go 1.24 veya üstü, pnpm ile Node.js 22 ve imajlar için Docker. Her bloğu deponun kök dizininden çalıştırın.

**Engine.** Dört demo upstream'i her biri ayrı bir terminalde başlatın:

```sh
cd engine
go build ./...
go run ./cmd/upstream -mode healthy   -listen :9001
go run ./cmd/upstream -mode slow      -listen :9002
go run ./cmd/upstream -mode flaky     -listen :9003
go run ./cmd/upstream -mode degrading -listen :9004
```

Compose kural dosyası upstream'leri konteyner adlarıyla (`upstream-healthy:9001` vb.) anar; bu adlar makinede çözümlenmez. `localhost`'u gösteren yerel bir kopya yazın ve vekili onunla başlatın:

```sh
cd engine
sed 's#//upstream-[a-z]*:#//localhost:#' ../deploy/chokepoint/rules.yaml > "${TMPDIR:-/tmp}/chokepoint-rules.yaml"
go run ./cmd/chokepoint -config "${TMPDIR:-/tmp}/chokepoint-rules.yaml"   # :8080'de vekil, :8081'de yönetim API'si
curl -i http://localhost:8080/orders
```

Kural dosyası olmadan vekil hiç rotasız başlar ve her isteğe `502 no route` ile yanıt verir; `-fallback-upstream http://localhost:9001` (ya da `CHOKEPOINT_FALLBACK_UPSTREAM`) eşleşmeyen istekleri bunun yerine tek bir upstream'e gönderir.

**Web ve imajlar:**

```sh
cd web
pnpm install
pnpm build
cd ..
docker build -t chokepoint-engine engine
docker build -t chokepoint-web web
```

Vekil ayarlarını bayraklardan ya da ortam değişkenlerinden okur: `CHOKEPOINT_LISTEN` (`:8080`), `CHOKEPOINT_ADMIN_LISTEN` (`:8081`), `CHOKEPOINT_CONFIG` (kural dosyası; varsayılanı `/etc/chokepoint/rules.yaml`, Compose `deploy/chokepoint/rules.yaml` dosyasını buraya bağlar), `CHOKEPOINT_FALLBACK_UPSTREAM`, `REDIS_ADDR`, `OTEL_EXPORTER_OTLP_ENDPOINT` ve `OTEL_SERVICE_NAME`. `OTEL_EXPORTER_OTLP_ENDPOINT` boşsa telemetri gönderimi kapalıdır. Pano yönetim API'sine `CHOKEPOINT_ADMIN_URL` üzerinden ulaşır. `CHOKEPOINT_ADMIN_TOKEN` (yalnızca ortam değişkeni; Compose bunu vekile ve panoya geçirir) tanımlıysa yönetim API'sinin `/healthz` dışındaki tüm uç noktaları bearer token ister; yönetim API'si yalnızca `CHOKEPOINT_ADMIN_HOSTS` içindeki ana makine adlarına yanıt verir (varsayılan `localhost`, `127.0.0.1`, `::1` ve `proxy`); `CHOKEPOINT_RULES_HISTORY`, `CHOKEPOINT_ADMIN_WS_MAX_CLIENTS` ve `CHOKEPOINT_ADMIN_ORIGINS` kural geçmişini, WebSocket istemci sınırını ve izin verilen tarayıcı kökenlerini ayarlar ([API](docs/api.md)). `CHOKEPOINT_CAPTURE` yakalamayı açar (varsayılan kapalı, Compose'da açık), `CHOKEPOINT_CAPTURE_CAPACITY` (1000 alışveriş) ve `CHOKEPOINT_CAPTURE_BODY_LIMIT` (gövde başına 65536 bayt) onu sınırlar, `CHOKEPOINT_CAPTURE_SQLITE` yakalamaların kalıcı tutulacağı SQLite dosyasını belirtir (boşsa yalnızca bellekte; Compose'da `-f deploy/docker-compose.capture-sqlite.yml` ekleyin), `CHOKEPOINT_CAPTURE_HEADER_LIMIT` (alışveriş başına yol, sorgu ve başlıklar için 16384 bayt) onu ayrıca sınırlar, `CHOKEPOINT_CAPTURE_REDACT` ve `CHOKEPOINT_CAPTURE_REDACT_QUERY` maskelenen başlık ve sorgu parametresi listelerinin yerine geçer. Yakalama açıkken yönetim token'ı yoksa (Compose demosundaki gibi) yönetim adresine ulaşabilen her şey (ana makinede loopback, Compose ağında `proxy:8081`) yakalamaları okuyabilir: trafik önemliyse `CHOKEPOINT_ADMIN_TOKEN` tanımlayın. `CHOKEPOINT_LOADGEN` yük koşularını etkinleştirir (varsayılan `auto`: yalnızca `CHOKEPOINT_ADMIN_TOKEN` tanımlıysa açık; Compose, yönetim portu yalnızca loopback'te olduğundan `true` verir); koşular, `CHOKEPOINT_LOADGEN_TARGETS` başka temel URL'ler listelemedikçe yalnızca vekilin kendi veri düzlemine gider; `CHOKEPOINT_LOADGEN_MAX_RPS` (5000), `CHOKEPOINT_LOADGEN_MAX_CONCURRENCY` (1000), `CHOKEPOINT_LOADGEN_MAX_DURATION` (10m), `CHOKEPOINT_LOADGEN_MAX_RUNS` (1) ve `CHOKEPOINT_LOADGEN_HISTORY` (20 rapor) onları sınırlar. `SIGHUP` kural dosyasını yeniden okur.

## Testler ve kalite kapıları

| Kapı | Komut | Ne çalıştırır |
|---|---|---|
| Go biçim | `gofmt -l engine` | Biçimlenmemiş bir Go dosyası varsa başarısız olur |
| Go lint | `golangci-lint run ./...` (`engine` içinde) | Modül için yapılandırılmış linter'lar |
| Go testleri | `go test -race ./...` (`engine` içinde) | Yarış dedektörüyle birim testleri |
| web lint | `pnpm lint` ve `pnpm format:check` (`web` içinde) | ESLint ve Prettier |
| web tipleri | `pnpm typecheck` (`web` içinde) | Katı `tsc --noEmit` |
| web testleri | `pnpm test` (`web` içinde) | Vitest |
| web derleme | `pnpm build` (`web` içinde) | Next.js üretim derlemesi |
| duman testi | `docker compose -f deploy/docker-compose.yml up -d --build --wait` ardından `scripts/smoke.sh` | Tüm yığın, her sağlık uç noktası ve bir vekil isteği |

Go testleri sızan goroutine'leri `goleak` ile denetler. Sınırlayıcıların tohumlu rastgele varış örüntüleri üzerinde özellik tabanlı testleri vardır ("hiçbir pencerede sınır artı patlama payından fazlasını kabul etmez"); Redis testleri `CHOKEPOINT_TEST_REDIS` ile verilen gerçek bir Redis'e karşı çalışır (CI bir tane başlatır), değişken boşsa atlanır.

### CI

Pull request'ler ve `main` dalına yapılan push'lar tek bir iş akışını, `ci.yml`'ı çalıştırır; dört işi vardır: `engine` (gofmt kontrolü, golangci-lint, `go test -race ./...`), `web` (`pnpm install --frozen-lockfile`, lint, biçim kontrolü, tip kontrolü, testler, derleme), `images` (engine ve web imajlarının Docker derlemesi) ve `smoke` (diğerlerinden sonra: Compose yığını `--wait` ile ayağa kalkar, `scripts/smoke.sh`, yakalama ve yeniden oynatma demosu ve SLO aşımını raporlaması gereken kısa bir yük rampası (degrading upstream'e karşı) çalışır, ardından `down -v`). Bir pull request yalnızca CI yeşilken birleştirilir. Kıyaslamalar ayrı bir `bench` iş akışında, elle tetiklendiğinde ve haftalık olarak çalışır; asla pull request kapısı değildir ([Kıyaslamalar](#kıyaslamalar)).

## Kıyaslamalar

P1 iletim ek yükü, 2026-12-09 tarihinde [`scripts/bench-p1.sh`](scripts/bench-p1.sh) ile ölçüldü. Kapalı döngü yük, 3 sn ısınmanın ardından üç adet 10 sn'lik koşunun medyanı; upstream, vekil ve yük üreteci aynı makinede loopback üzerinden çalışır. Kapının neden 2 ms hizmet süreli bir upstream kullandığı [ADR-0002](docs/adr/0002-benchmark-methodology.md) içinde açıklanıyor; tabloların tamamı [docs/benchmarks/p1-forwarding.md](docs/benchmarks/p1-forwarding.md) dosyasında.

| Ölçüm | Doğrudan | Chokepoint üzerinden | Sonuç |
|---|---:|---:|---|
| **Kapı:** verim, 2 ms upstream, 64 bağlantı | 23.752 istek/sn | 20.690 istek/sn | %12,9 ek yük (sınır %15): **GEÇTİ** |
| Eklenen gecikme, sıfır gecikmeli upstream, 8 bağlantı | p50 0,214 ms, p99 0,788 ms | p50 0,464 ms, p99 1,411 ms | p50 **+0,250 ms**, p99 **+0,623 ms** |
| Çekirdek başına verim, vekil `GOMAXPROCS=1` ile sabit, 64 bağlantı | | 14.451 istek/sn | yalnızca raporlanır |
| Verim, sıfır gecikmeli upstream, 64 bağlantı | 82.890 istek/sn | 47.957 istek/sn | %42,1 ek yük, kapı yok |

Sıfır gecikmeli oran büyük ölçüde vekilin maliyetini değil, fazladan ağ atlamasını ölçer: hiç iş yapmayan bir upstream'de vekil üzerinden giden her istek iki bağlantıdan geçer (istemciden vekile, vekilden upstream'e), doğrudan çağrı ise birinden; bu yüzden her vekil aşağı yukarı bu kadar kaybeder. Kapı bu nedenle gerçek hizmet süresi olan bir upstream kullanır; sıfır gecikmeli rakam ise atlamanın maliyeti görünür kalsın diye yayımlanır.

**Makine:** AMD Ryzen 5 7600 (6 çekirdek, 12 iş parçacığı), 12 CPU'nun göründüğü bir konteynerde Linux 6.18 (WSL2, x86_64), Go 1.24.13; çekirdek başına koşu dışında her yerde varsayılan `GOMAXPROCS`.

**Yeniden üretmek için:** deponun kök dizininden `scripts/bench-p1.sh` komutunu çalıştırın (kararlı rakamlar için bir Linux konteyneri önerilir). Betik ikili dosyaları derler, dört ölçümü yapar, `docs/benchmarks/p1-forwarding.md` dosyasını yeniden yazar ve kapı geçilemezse sıfırdan farklı bir kodla çıkar; `SERVICE_TIME`, `CONC`, `DUR` ve `RUNS` varsayılanları değiştirir. `bench` iş akışı aynı betiği elle tetiklendiğinde ve haftalık olarak çalıştırır; asla pull request kapısı değildir.

P2 kopyalar arası sınırlayıcı doğruluğu, 2026-12-10 tarihinde [`scripts/bench-p2-limiter.sh`](scripts/bench-p2-limiter.sh) ile ölçüldü: iki vekil kopyası, 40 sn boyunca saniyede 400 isteklik açık model yük altında Redis'te 100 istek/sn'lik bir `sliding_window` sınırını paylaşır. Eşit aralıklı varışlarla **100,00 istek/sn**, Poisson varışlarla **99,97 istek/sn** kabul ettiler (kapı 95 ile 105 arası: **GEÇTİ**); aynı düzende yerel token bucket 200 istek/sn kabul eder. Tam tablo: [docs/benchmarks/p2-limiter-accuracy.md](docs/benchmarks/p2-limiter-accuracy.md); tasarım ve ödünleşimler: [ADR-0003](docs/adr/0003-sliding-window-rate-limit.md). Yük üretecinin bir referans araçla karşılaştırılması (P5) kendi fazıyla gelecek.

P3 yük altında sıcak yenileme, 2026-12-10 tarihinde [`scripts/bench-p3-reload.sh`](scripts/bench-p3-reload.sh) ile ölçüldü: tek bir rotaya 40 sn boyunca saniyede 2000 isteklik açık model yük gönderilirken kural seti her 250 ms'de `PUT /rules` ile değiştirildi (159 değişiklik: sınırlayıcı, devre kesici, zaman aşımı ve upstream değişimleri, eklenip kaldırılan bir rota); upstream hiçbir zaman 5xx döndürmez. 80.000 isteğin tamamı 200 aldı: vekilden **0 adet 5xx** (kapı: sıfır, **GEÇTİ**); her 20 ms'de bir değişiklikle (1999 değişiklik) yapılan zorlama koşusu da aynı sonucu verdi. Tam tablo: [docs/benchmarks/p3-hot-reload.md](docs/benchmarks/p3-hot-reload.md); tasarım: [ADR-0004](docs/adr/0004-versioned-rules-hot-reload.md).

P4 yakalama ek yükü, 2026-12-10 tarihinde [`scripts/bench-p4-capture.sh`](scripts/bench-p4-capture.sh) ile ölçüldü: P1 eşiğinde (GET, 2 ms upstream, 64 bağlantı) her istek yakalanırken doğrudan erişime göre verim kaybı bellekte **%12.8**, SQLite ile %12.5 (sınır %15, **GEÇTİ**), yakalama kapalıyken %12.1. Geri yansıtılan 2 KiB'lık JSON POST gövdesiyle (raporlanır, eşik uygulanmaz) vekil yakalamasız %17.0'de, yakalamayla %17.9 (bellek) ve %19.3 (SQLite): yakalama iki gövde kopyası için bir ila iki puan ekliyor. Tam tablo: [docs/benchmarks/p4-capture-overhead.md](docs/benchmarks/p4-capture-overhead.md); tasarım: [ADR-0005](docs/adr/0005-capture-and-replay.md).

P5 yük üreteci, 2026-12-10 tarihinde ölçüldü: degrading upstream'e karşı `/reports` üzerinde 50'den 800 istek/sn'ye açık model rampa ([`scripts/demo-p5.sh`](scripts/demo-p5.sh)) p99'un 250 ms'yi 17. saniyede, **378 istek/sn sunulurken** aştığını raporluyor (SLO içindeki son saniye 359 istek/sn; upstream yaklaşık 400 istek/sn üzerinde kararlı duruma ulaşamaz) ([sonuçlar](docs/benchmarks/p5-degrading-ramp.md)). vegeta v12.12.0'a karşı 500, 2000 ve 5000 istek/sn'de ([`scripts/bench-p5-loadgen.sh`](scripts/bench-p5-loadgen.sh)) üreteç hızı %0.01 içinde tutuyor ve hizmet süresi yüzdelikleri vegeta'nınkilerle yaklaşık %1 içinde örtüşüyor; planlanan gönderim anından ölçülen gecikme medyanda 0.4-0.6 ms daha yüksek ([sonuçlar](docs/benchmarks/p5-loadgen-accuracy.md); tasarım: [ADR-0006](docs/adr/0006-coordinated-omission.md)).

## Proje durumu

| Faz | Kapsam | Durum |
|---|---|---|
| P0 | İskelet: Go modülü, Next.js pano kabuğu, demo upstream'ler ve gözlemlenebilirlikle Compose yığını, CI | Tamamlandı |
| P1 | İletim çekirdeği: dinleyici, yönlendirici, upstream havuzu, zaman aşımları, akış, başlık hijyeni, düzgün kapanış | Tamamlandı |
| P2 | Sınırlayıcılar ve devre kesici: token bucket, Redis kayan pencere, devre kesici, özellik tabanlı testler | Tamamlandı |
| P3 | İstatistik ve yönetim: rota başına istatistik motoru, yönetim REST ve WebSocket, sıcak yenilemeli sürümlü kurallar | Tamamlandı |
| P4 | Yakalama ve yeniden oynatma: yakalama halkası, süzgeçler, düzenleyip yeniden oynatma, yanıt farkı | Tamamlandı |
| P5 | Hata enjeksiyonu ve yük üreteci: gecikme, durum ve düşürme hataları, açık ve kapalı modeller, rampalar, koşu raporları | Tamamlandı |
| P6 | Pano ve gözlemlenebilirlik cilası: trafik duvarı, histogramlar, kural düzenleyici, yük koşusu görünümü, vekil üzerinden izler, Grafana panosu, demo kaydı, kıyaslamalar | Planlandı |
| M7 | Yeniden deneme bütçeleri ve hedging: bütçeli yeniden denemeler, rotanın p95 gecikmesinden sonra yedek istekler, kuyruk gecikmesi kıyaslaması | Tamamlandı |

Güncel faz, açık pull request, son CI sonucu ve sonraki adım [docs/STATUS.md](docs/STATUS.md) dosyasında izlenir.

### Bilinen sınırlamalar

- **Önce motor, sonra pano:** hata enjeksiyonu ve yük koşuları kurallar ve yönetim API'si üzerinden çalışır; pano görünümleri P6'da gelecek. Yük koşuları vekilin süreç ve CPU'sunu paylaşır, raporları yalnızca bellekte tutulur. Sınırlayıcının ya da devre kesicinin geri çevirdiği istekler yakalanmaz; maskeleme yalnızca başlıkları kapsar, gövdeleri, yolları ve sorgu dizgelerini kapsamaz. Kural sürümleri bellekte tutulur: yönetim API'siyle yapılan değişiklikler yeniden başlatmada kaybolur ve tek bir kopyaya uygulanır.
- **Yalnızca HTTP/1.1:** HTTP/2, gRPC ve HTTPS araya girme çekirdek kapsamın dışında.
- **Ekran görüntüsü değil, maket:** tasarım önizlemesi çalışan panoyu değil, planlanan panoyu gösterir.
- **Kıyaslamalar iletimi, sınırlayıcı doğruluğunu, sıcak yenilemeyi, yakalama ek yükünü ve yük üretecini kapsıyor:** rakamlar tek bir geliştirme makinesinden alındı.

## Proje yapısı

```text
Chokepoint/
├── engine/                Go modülü: cmd/chokepoint (vekil + yönetim API'si), cmd/upstream (demo upstream'ler), internal/ paketleri
├── web/                   Next.js panosu
├── deploy/
│   ├── docker-compose.yml Tek komutluk yığın
│   ├── chokepoint/        Varsayılan kural dosyası
│   └── observability/     OpenTelemetry Collector, Prometheus, Tempo, Grafana hazırlığı
├── scripts/smoke.sh       CI'ın kullandığı sağlık ve vekil duman testi
├── docs/                  Mimari, durum, ADR'ler, tasarım maketleri
└── .github/workflows/     CI
```

## Belgeler

| Belge | İçerik |
|---|---|
| [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) | Bileşen ve istek akışı diyagramları, paketler, kural modeli, temel mühendislik problemleri |
| [docs/adr/](docs/adr/) | Mimari karar kayıtları: [0001](docs/adr/0001-own-forwarding-loop.md) `httputil.ReverseProxy` yerine kendi iletim döngüsü, [0002](docs/adr/0002-benchmark-methodology.md) iletim ek yükü için kıyaslama yöntemi, [0003](docs/adr/0003-sliding-window-rate-limit.md) paylaşılan hız sınırları için Redis'te ağırlıklı kayan pencere sayacı, [0004](docs/adr/0004-versioned-rules-hot-reload.md) atomik sıcak yenilemeli sürümlü kurallar, [0005](docs/adr/0005-capture-and-replay.md) yakalama ve süreç içi yeniden oynatma, [0006](docs/adr/0006-coordinated-omission.md) yük üretecinde koordineli ihmal |
| [docs/benchmarks/](docs/benchmarks/) | Kaydedilmiş kıyaslama sonuçları: [P1 iletim](docs/benchmarks/p1-forwarding.md), [P2 sınırlayıcı doğruluğu](docs/benchmarks/p2-limiter-accuracy.md), [P3 sıcak yenileme](docs/benchmarks/p3-hot-reload.md), [P4 yakalama ek yükü](docs/benchmarks/p4-capture-overhead.md), [P5 degrading rampası](docs/benchmarks/p5-degrading-ramp.md), [P5 yük üreteci doğruluğu](docs/benchmarks/p5-loadgen-accuracy.md) |
| [docs/api.md](docs/api.md) | Yönetim API'si: kurallar, sürümler, geri alma, istatistikler, WebSocket akışı, yakalamalar, yeniden oynatma ve fark, kimlik doğrulama |
| [docs/STATUS.md](docs/STATUS.md) | Güncel faz, açık pull request, son CI sonucu, sonraki adım |

## Lisans

[MIT Lisansı](LICENSE) ile yayımlanmıştır.
