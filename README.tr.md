<div align="center">

# Chokepoint

**Go ile HTTP katmanından başlayarak yazılmış bir ters vekil sunucu (reverse proxy), hız sınırlayıcı ve yük üreteci: tek bir panodan trafiği kısmak, bozmak ve yeniden oynatmak, bir servisin tam olarak nerede çöktüğünü göstermek için.**

[English](README.md) | Türkçe

[![CI](https://github.com/ayberkaarda/Chokepoint/actions/workflows/ci.yml/badge.svg)](https://github.com/ayberkaarda/Chokepoint/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

<img src="docs/images/demo.gif" alt="Chokepoint demosu: canlı rotalarla trafik duvarı, gecikme enjekte eden bir kural değişikliği, açılıp kapanan bir devre kesici, farkıyla yeniden oynatılan yakalanmış bir istek ve kırılma noktasını işaretleyen bir yük rampası" width="900">

</div>

Chokepoint tek bir vekil çekirdeğinin üç kullanımıdır: **ağ geçidi** (yönlendirme, kopyalar arasında paylaşılan hız sınırları, devre kesiciler, yeniden denemeler ve hedging, canlı yüzdelikler, çalışırken değişen kurallar), **inceleyici** (yakalama, süzme, düzenleyip yeniden oynatma, fark) ve **kaos ve yük stüdyosu** (hata enjeksiyonu, açık ve kapalı modelli yük koşuları, kırılma noktası raporları). Her istek OpenTelemetry ile vekilden upstream'e kadar izlenir; Next.js panosu tüm bunları yönetim API'si üzerinden sürer.

**Göz atmaya değer:**

- **`httputil.ReverseProxy` değil, kendi iletim döngüsü.** Çekirdek yol doğrudan `net/http` üzerine yazıldı: bağlantı havuzu ve zaman aşımlarıyla ayarlanmış bir upstream transport'u, hop-by-hop başlıkların temizlenmesi, `X-Forwarded-*`, akış hâlinde gövdeler, WebSocket geçişi ve düz `func(Handler) Handler` biçiminde ara katmanlar; böylece bir isteğin her adımı görünür ve ölçülebilir. Eklediği gecikme **p50'de +0,25 ms, p99'da +0,62 ms** ([ADR-0001](docs/adr/0001-own-forwarding-loop.md), [ölçüm](docs/benchmarks/p1-forwarding.md)).
- **Tek Redis gidiş-dönüşünde dağıtık hız sınırı.** Paylaşılan sınırlayıcı, önceki pencereyi ağırlıklandıran bir kayan pencere sayacıdır ve Redis saatinde tek bir Lua betiği olarak çalışır; kopyalar oku-değiştir-yaz yarışı olmadan tek bir sınırı paylaşır: 100 istek/sn'yi paylaşan iki kopya 400 istek/sn yük altında **100,00 istek/sn** kabul etti ([ADR-0003](docs/adr/0003-sliding-window-rate-limit.md)). Redis çökerse her kopya yerel bir token bucket'a döner, asla "sınırsız"a değil.
- **Hiçbir isteği düşürmeden kural yenileme.** Kural değişikliği doğrulanır ve değişmez bir anlık görüntüye derlenir; eskisinin yerine bütün olarak bir `atomic.Pointer` arkasında geçer, değişmeyen rotaların sınırlayıcı ve devre kesici durumu korunur. 2000 istek/sn altında 1999 kural değişikliği **0 adet 5xx** üretti ([ADR-0004](docs/adr/0004-versioned-rules-hot-reload.md)).
- **Yalan söylemeyen yük rakamları.** Açık modelli üreteç her isteği planlanan anında gönderir ve gecikmeyi bu planlanan başlangıçtan ölçer, böylece coordinated omission hatasını düzeltir; hızını vegeta'nın %0,01'i içinde tutar ve bozulan bir servisin dirsek noktasını kendisi bulur ([ADR-0006](docs/adr/0006-coordinated-omission.md), [ADR-0007](docs/adr/0007-breaking-point-detection.md)).
- **Bütçe içinde hedging ile kuyruk gecikmesi kısalır.** Rotanın p95'inden sonra gönderilen ek bir kopya p99'u **301 ms'den 23 ms'ye** indirir ve upstream'e yalnızca %5 ek yük bindirir; yeniden denemeler başarılı isteklerle beslenen bir bütçeyle sınırlıdır, bu yüzden ölü bir upstream %200 yerine %2,9 ek yük görür ([ADR-0008](docs/adr/0008-retry-budgets-and-hedging.md)).
- **Her karar bir izde (trace) görünür.** İstek başına bir sunucu span'i rota, upstream, deneme sayısı ve sonucu taşır; sınırlayıcı, devre kesici, hata, yeniden deneme ve hedging kararları olay (event) olarak eklenir. Her upstream denemesi bir alt span'dir (kaybeden hedge'ler `cancelled` olarak işaretlenir) ve `traceparent` başlığı upstream'e ulaşır. İzleme kapalıyken hiçbir şey oluşturulmaz ([gözlemlenebilirlik](docs/observability.md)).
- **Sır sızdırmayan yakalamalar.** İstek/yanıt çiftleri gövde sınırı olan sınırlı bir halkada tutulur; maskeleme listesi her şey saklanmadan önce uygulanır. Yeniden oynatma her zaman vekilin kendi yönlendirme tablosundan geçer, çağıranın adını verdiği bir sunucuya asla gitmez ([ADR-0005](docs/adr/0005-capture-and-replay.md)).

## Demo

<img src="docs/images/demo.gif" alt="Chokepoint demo kaydı" width="900">

Kayıt, Compose yığını üzerinde 60 saniyelik demo senaryosunu izler:

1. **Trafik duvarı:** rotalar akıyor, p99 çizgileri sabit.
2. **Kuralı canlı düzenleme:** `/orders` isteklerinin %10'una 300 ms eklenir; gecikme histogramında bir saniye içinde ikinci bir tümsek belirir.
3. **`flaky`'yi bozma:** `/payments` rotasının devre kesicisi açılır (kart kırmızıya döner), yarı açık denemeler geçer, yeniden kapanır.
4. **Yeniden oynatma:** yakalanmış bir istek seçilir, bir alanı değiştirilir, yeniden oynatılır ve fark okunur.
5. **Yük koşusu:** `degrading`'e karşı bir rampa; rapor p99'un SLO'yu aştığı yeri ve kırılma noktasını işaretler.

## Özellikler

- **Ağ geçidi modu.** Yol bölüt sınırlarında en uzun önek eşleşmesiyle yönlendirme (`/orders`, `/orders/1` ile eşleşir, `/orderszzz` ile eşleşmez) ve isteğe bağlı yöntemler; bir upstream'in uç noktaları arasında sırayla dağıtım; rota başına upstream hareketsizlik zaman aşımı (`504`) ve istek gövdesi boşta kalma zaman aşımı (`408`); nokta bölütlü yollar `400` ile reddedilir; akış hâlinde ve parçalı yanıtlar, trailer'lar ve WebSocket geçişi; kapanışta düzgün boşaltma. Kilitsiz yerel token bucket ya da tüm kopyaların paylaştığı Redis kayan penceresiyle, rota, istemci IP'si veya başlık başına hız sınırlama (`Retry-After` ve `X-RateLimit-*` ile `429`). Rota başına devre kesici (kapalı, açık, deneme kotalı yarı açık; açıkken `Retry-After` ile `503`, upstream'e gidilmez). Bütçeli yeniden denemeler (bağlantı hatalarında ya da seçilen 5xx durumlarında, yalnızca güvenli olduğunda) ve bir gecikme yüzdeliğinden sonra hedge istekleri ([API](docs/api.md#retries-and-hedging)). REST ve saniyede bir kare gönderen WebSocket üzerinden canlı rota istatistikleri (istek hızı, durum kodları, saniyelik histogramlardan p50/p95/p99). Çalışırken geçmiş, geri alma, iyimser eşzamanlılık ve düzenleyiciler için bir JSON Şeması ile değiştirilen sürümlü kurallar ([API](docs/api.md)).
- **İnceleme modu.** İstek/yanıt çiftlerinin yakalanması (sınırlı bellek içi halka, isteğe bağlı SQLite, sınırlı gövdeler, maskelenen kimlik bilgisi başlıkları ve sorgu parametreleri, akış değişmeden), bir süzgeç dili (rota, yol, yöntem, sunucu, upstream, durum veya sınıfı, gecikme, metin, olumsuzlama), vekilin kendi zincirinden geçen düzenleyip yeniden oynatma ve iki yanıtın farkı: durum, başlıklar ve gövde için JSON-pointer yollarıyla yapısal JSON farkı ya da satır farkı ([API](docs/api.md#captures)). Her yakalama kendi izinin `trace_id` değerini taşır.
- **Kaos/Yük modu.** Kurala bağlı hatalar (titreşimli gecikme, hata durumu, düşürülen bağlantı; her biri bir olasılıkla), açık ve kapalı modelli, sabit hızlı, doğrusal rampalı ve basamaklı yük koşuları; sunulan ve ulaşılan hız, goodput, hata oranı, kaçırılan gönderimler ve zaman içindeki gecikme dağılımını veren bir koşu raporu. Rapor p99'un SLO'yu aştığı yeri, goodput'un sunulan hıza göre dirsek noktasını ve SLO içinde sürdürülen en yüksek hızı işaretler. İki koşu JSON ya da kendi içinde tam bir HTML raporu olarak yan yana karşılaştırılır ([API](docs/api.md#load-runs)).
- **Gözlemlenebilirlik.** OTLP ile bir Collector'a, oradan Prometheus ve Tempo'ya giden OpenTelemetry izleri ve metrikleri; her vekil metriği için hazır gelen, bir gecikme örneğinin arkasındaki izi açan exemplar'lı bir Grafana panosu; `trace_id` taşıyan yapılandırılmış JSON günlükleri ([gözlemlenebilirlik](docs/observability.md)).
- **Pano.** Yönetim API'si üzerinde bir Next.js uygulaması: canlı trafik duvarı, sınırlayıcı ve devre kesici durumuyla rota başına gecikme histogramları, kuralların JSON Şemasıyla doğrulanan bir kural düzenleyici, yeniden oynatma ve farkla yakalama gezgini ve yük koşusu görünümü.

## Ekranlar

### Trafik duvarı

Her rota için canlı istek hızı grafiği, durum kodu dağılımı ve p50/p95/p99 çizgileri olan bir kart.

<img src="docs/images/screens/01-traffic-wall.png" alt="Trafik duvarı: her rota için istek hızı, durum kodları ve gecikme yüzdelikleri olan kartlar" width="900">

### Rota ayrıntısı

Bir rotanın kayan pencere üzerindeki gecikme histogramı, sınırlayıcı ve devre kesici durumuyla.

<img src="docs/images/screens/02-route-detail.png" alt="Rota ayrıntısı: bir rotanın gecikme histogramı, yüzdelikleri, sınırlayıcı ve devre kesici durumu" width="900">

### Kural düzenleyici

JSON Şemasına göre düzenlenen, atomik geçişten önce doğrulanan, geçmişi ve geri alması olan sürümlü kural kümesi.

<img src="docs/images/screens/03-rule-editor.png" alt="Kural düzenleyici: şemayı bilen bir düzenleyicide doğrulama ve sürüm geçmişiyle kural kümesi" width="900">

### Yakalama gezgini

Rota, durum, gecikme ve metin üzerinde süzgeç diliyle yakalanmış istek/yanıt çiftleri.

<img src="docs/images/screens/04-capture-explorer.png" alt="Yakalama gezgini: yakalanmış alışverişlerin süzülmüş tablosu" width="900">

### Yeniden oynatma ve fark

Düzenlenip yeniden oynatılan yakalanmış bir istek ve özgün ile yeni yanıtın JSON farkı.

<img src="docs/images/screens/05-replay-diff.png" alt="Yeniden oynatma ve fark: düzenlenip yeniden oynatılan bir istek ve iki yanıtın yapısal farkı" width="900">

### Yük koşusu

Bozulan upstream'e karşı bir rampa: zaman içinde sunulan ve ulaşılan hız, hatalar ve p99; SLO aşımı ve kırılma noktası işaretli.

<img src="docs/images/screens/06-load-run.png" alt="Yük koşusu: bir rampa boyunca hız, hatalar ve p99, SLO aşımı ve kırılma noktası işaretli" width="900">

## Mimari

```mermaid
flowchart LR
  APP["İstemci trafiği"]
  subgraph Proxy["Chokepoint vekili (Go, tek süreç)"]
    L["Veri düzlemi :8080<br/>HTTP/1.1"]
    subgraph Chain["Ara katman zinciri"]
      OBS["Gözlem<br/>durum, süre, sunucu span'i"]
      RT["Rota eşleme<br/>en uzun önek"]
      RL["Hız sınırlayıcı<br/>429"]
      CB["Devre kesici<br/>503"]
      CAP["Yakalama noktası"]
      FI["Hata enjeksiyonu<br/>gecikme, durum, düşürme"]
      FW["İletim<br/>yeniden deneme, hedge"]
    end
    UP["Upstream havuzları<br/>keep-alive, zaman aşımları"]
    STATS["İstatistik motoru<br/>rota başına 1 sn histogramlar"]
    CFG["Kural deposu<br/>sürümler, atomik geçiş"]
    LG["Yük üreteci<br/>açık ve kapalı model"]
    ADMIN["Yönetim API'si :8081<br/>REST + WebSocket"]
  end
  REDIS[("Redis<br/>paylaşılan kayan pencereler")]
  CS[("Yakalama deposu<br/>halka + isteğe bağlı SQLite")]
  UI["Pano<br/>(Next.js)"]
  SVC["Demo upstream'ler<br/>healthy, slow, flaky,<br/>degrading, tail"]
  OTEL["OTel Collector<br/>→ Prometheus, Tempo<br/>→ Grafana"]

  APP --> L --> OBS --> RT --> RL --> CB --> CAP --> FI --> FW --> UP --> SVC
  RL <--> REDIS
  CAP --> CS
  OBS --> STATS
  ADMIN --> CFG
  CFG -. "derlenmiş tablo" .-> RT
  STATS -- "1 sn kareler" --> ADMIN
  CS --> ADMIN
  UI <-- "REST + WS" --> ADMIN
  ADMIN --> LG
  LG -- "HTTP" --> L
  Proxy -. "OTLP" .-> OTEL
  SVC -. "OTLP" .-> OTEL
```

Zincir bu sırayla çalışır: gözlem (en dışta: zincirin geri kalanı bitince durumu, süreyi ve rotayı kaydeder, isteğin sunucu span'ine sahiptir), rota eşleme, hız sınırlayıcı, devre kesici, yakalama noktası, hata enjeksiyonu ve iletim. Yakalama noktası hataları ve iletimi sarar, bu yüzden enjekte edilen yanıtlar da yakalanır; devre kesici hataların dışında durur, bu yüzden enjekte edilen bir 5xx başarısızlık sayılır. Yeniden denemeler ve hedge'ler iletimin içinde olur: çevresindeki aşamalar tek bir istek ve tek bir yanıt görür. Kural değişikliği doğrulanır, derlenir ve bütün olarak geçirilir; yük üreteci aynı süreçte çalışır ve veri düzlemine herhangi bir istemci gibi gönderir.

Bir kural sıcak yenilenirken zincirden geçen bir istek:

```mermaid
sequenceDiagram
  autonumber
  participant D as Pano
  participant A as Yönetim API'si
  participant C as İstemci
  participant P as Vekil zinciri
  participant R as Redis
  participant S as Upstream
  D->>A: If-Match "41" ile PUT /rules (v42: /orders 100 istek/sn, %10'a 300 ms gecikme)
  A->>A: katı çözümleme, doğrulama, derleme
  A->>P: yönlendirme tablosunun atomik geçişi (yoldaki istekler v41'de kalır)
  A-->>D: 200, ETag "42"
  C->>P: GET /orders/7 (isteğe bağlı traceparent)
  P->>P: gözlem: sunucu span'i; rota eşleme /orders
  P->>R: kayan pencere denetimi (tek Lua çağrısı)
  alt sınırın üstünde
    R-->>P: reddedildi
    P-->>C: 429 + Retry-After (sonuç rate_limited)
  else kabul edildi
    R-->>P: izin verildi
    P->>P: devre kesici kapalı mı? yakalama noktası; hata zarı (p = 0,1 ile 300 ms gecikme)
    P->>S: 1. deneme (istemci span'i, traceparent)
    opt rotanın p95'inden yavaş (hedge kuralı)
      P->>S: başka bir uç noktaya 2. deneme; ilk yanıt kazanır, diğeri iptal edilir
    end
    S-->>P: yanıt başlıkları, akış hâlinde gövde
    P-->>C: yanıt geldikçe aktarılır
    P->>P: devre kesici sonucu, trace_id'li yakalama kaydı, durum ve gecikme kaydı
  end
  A-->>D: saniyede bir WebSocket karesi (hız, kodlar, p50/p95/p99), grafikler kıpırdar
```

Paketler, kural modeli ve temel mühendislik sorunları [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) içinde; izler, metrikler ve Grafana panosu [docs/observability.md](docs/observability.md) içinde.

## Teknoloji yığını

| Bileşen | Yol | Yığın |
|---|---|---|
| engine | [`engine`](engine) | Go 1.26 modülü: `cmd/chokepoint` (vekil veri düzlemi, yönetim API'si, yük üreteci), `cmd/upstream` (`healthy`, `slow`, `flaky`, `degrading` ve `tail` modlu demo upstream), `cmd/bench` (ölçümler için yük sürücüsü); `log/slog` JSON günlükleri, OTLP/HTTP üzerinden OpenTelemetry, Redis, saf Go SQLite |
| web | [`web`](web) | Next.js (App Router, standalone çıktı), katı TypeScript, pnpm, ESLint, Prettier, Vitest, Playwright |
| deploy | [`deploy`](deploy) | Docker Compose: vekil, Redis, beş demo upstream, web, OpenTelemetry Collector, Prometheus, Tempo, hazır veri kaynakları ve panosuyla Grafana |
| CI | [`.github/workflows`](.github/workflows) | GitHub Actions: her pull request'te engine, web, imaj derleme ve Compose duman testi işleri; ölçümler istek üzerine ve haftalık |

## Tek komutla çalıştırma

Gereksinim: Compose v2 ile Docker. Makinede başka hiçbir şey ve harici API anahtarı gerekmez.

```sh
git clone https://github.com/ayberkaarda/Chokepoint.git
cd Chokepoint
docker compose -f deploy/docker-compose.yml up --build
```

Her servisin bir sağlık denetimi var ve bağımlı servisler bağımlılıkları sağlıklı olana kadar bekler. Ardından panoyu <http://localhost:3000>, Grafana'yı <http://localhost:3001> adresinde (**Chokepoint overview** panosu) açın ve vekilden istek gönderin:

```sh
curl -i http://localhost:8080/orders
scripts/smoke.sh         # her sağlık ucu ve vekilden geçen bir istek
scripts/demo-p4.sh       # yakalama, süzme, düzenleyerek yeniden oynatma, fark
scripts/demo-p5.sh       # bozulan upstream'e karşı yük rampası ve kırılma noktası
scripts/trace-check.sh   # Tempo'ya kadar izlenen bir istek, Grafana panosu, exemplar'lar
```

`:8080` üzerindeki veri düzlemi [`deploy/chokepoint/rules.yaml`](deploy/chokepoint/rules.yaml) dosyasına göre yönlendirir: `/orders` → `upstream-healthy` (`X-Api-Key` başına saniyede 100 istek, Redis'te paylaşılır), `/search` → `upstream-slow`, `/payments` → `upstream-flaky` (yanıtların yaklaşık %20'si bilerek `500`, bu yüzden devre kesicisi sürekli trafikte açılır), `/reports` → `upstream-degrading` (gecikme eşzamanlılıkla büyür), `/catalog` → `upstream-tail` (yanıtların %2'si 300 ms sürer; rotanın p95'inden sonra hedge edilir, yeniden denemeleri bütçelidir), `/limited` (istemci IP'si başına 10 saniyede beş istek) ve geri kalan her şey → `upstream-healthy`.

| Servis (compose adı) | Makine portu | Sağlık |
|---|---|---|
| `proxy` veri düzlemi | 8080 | yönetim portunda `GET /healthz` |
| `proxy` yönetim API'si ([başvuru](docs/api.md)), yalnızca loopback | 8081 | `GET /healthz` → 200 `{"status":"ok"}` |
| `web` (pano), yalnızca loopback | 3000 | `GET /api/health` → 200 |
| `grafana`, yalnızca loopback | 3001 (konteynerde 3000) | `GET /api/health` |
| `prometheus` | 9090 | `GET /-/ready` |
| `tempo` | 3200 | `GET /ready` |
| `otel-collector` | 4317 (gRPC), 4318 (HTTP), 13133 (sağlık) | `GET :13133/` |
| `redis`, parola gerekir | 6379 | `redis-cli ping` (`REDISCLI_AUTH` ile) |
| `upstream-healthy`, `-slow`, `-flaky`, `-degrading`, `-tail` | 9001 ile 9005 arası | `GET /healthz` |

Veri düzlemi dışındaki her port yalnızca loopback üzerinde yayımlanır. Grafana yerel demo için anonim ziyaretçileri Viewer olarak alır (bir Viewer yollar ve istemci adresleri dahil her izi ve metriği okuyabilir); yönetici parolası `GRAFANA_ADMIN_PASSWORD` değişkeninden gelir, yoksa her başlangıçta rastgele üretilir. Redis parola ister: ayarlıysa `REDIS_PASSWORD`, değilse ilk başlangıçta rastgele üretilip yalnızca Redis ile vekilin bağladığı `redis-auth` biriminde tutulan bir parola (`docker compose -f deploy/docker-compose.yml exec redis cat /run/redis-auth/password` gösterir; `down -v` siler). Grafana'yı ya da panoyu loopback dışına açmadan önce `CHOKEPOINT_ADMIN_TOKEN`, `GF_AUTH_ANONYMOUS_ENABLED=false` ve `GF_AUTH_DISABLE_LOGIN_FORM=false` ayarlayın ve önüne kimlik doğrulayan bir vekil koyun.

## Kaynaktan derleme

Gereksinimler: Go 1.26 veya üstü, pnpm ile Node.js 22 ve imajlar için Docker. Her bloğu depo kökünden çalıştırın.

**Engine.** Demo upstream'leri her biri kendi terminalinde başlatın:

```sh
cd engine
go build ./...
go run ./cmd/upstream -mode healthy   -listen :9001
go run ./cmd/upstream -mode slow      -listen :9002
go run ./cmd/upstream -mode flaky     -listen :9003
go run ./cmd/upstream -mode degrading -listen :9004
go run ./cmd/upstream -mode tail      -listen :9005
```

Compose kural dosyası upstream'leri konteyner adlarıyla anar ve makine bu adları çözemez. `localhost`'u gösteren yerel bir kopya yazın ve vekili onunla başlatın:

```sh
cd engine
sed 's#//upstream-[a-z]*:#//localhost:#' ../deploy/chokepoint/rules.yaml > "${TMPDIR:-/tmp}/chokepoint-rules.yaml"
go run ./cmd/chokepoint -config "${TMPDIR:-/tmp}/chokepoint-rules.yaml"   # vekil :8080, yönetim API'si 127.0.0.1:8081
curl -i http://localhost:8080/orders
```

Kural dosyası olmadan vekil hiç rota olmadan başlar ve her isteğe `404 no route` ile yanıt verir; `-fallback-upstream http://localhost:9001` (ya da `CHOKEPOINT_FALLBACK_UPSTREAM`) eşleşmeyen istekleri tek bir upstream'e gönderir.

**Web ve imajlar:**

```sh
cd web
pnpm install
pnpm build
cd ..
docker build -t chokepoint-engine engine
docker build -t chokepoint-web web
```

### Yapılandırma

Vekil ayarlarını bayraklardan ya da ortamdan okur (`chokepoint -h` tüm bayrakları listeler):

| Alan | Değişkenler |
|---|---|
| Dinleyiciler ve kurallar | `CHOKEPOINT_LISTEN` (`:8080`), `CHOKEPOINT_ADMIN_LISTEN` (`127.0.0.1:8081`; başka bir adres token ya da `CHOKEPOINT_ADMIN_INSECURE=true` ister), `CHOKEPOINT_CONFIG` (`/etc/chokepoint/rules.yaml`, `SIGHUP` ile yeniden okunur), `CHOKEPOINT_FALLBACK_UPSTREAM`, `CHOKEPOINT_UPSTREAM_TIMEOUT`, `CHOKEPOINT_BODY_TIMEOUT`, `CHOKEPOINT_SHUTDOWN_GRACE` |
| Yönetim API'si | `CHOKEPOINT_ADMIN_TOKEN` (yalnızca ortamdan: `/healthz` dışındaki her uçta bearer token), `CHOKEPOINT_ADMIN_INSECURE` (loopback dışı bir adreste token'sız yönetim API'sine izin verir), `CHOKEPOINT_ADMIN_HOSTS` (DNS rebinding'e karşı Host izin listesi), `CHOKEPOINT_ADMIN_ORIGINS`, `CHOKEPOINT_RULES_HISTORY`, `CHOKEPOINT_ADMIN_WS_MAX_CLIENTS` |
| Redis | `REDIS_ADDR` (boşsa kayan pencereler kopya başına uygulanır), `REDIS_USERNAME`, `REDIS_PASSWORD`, `REDIS_TLS`, `CHOKEPOINT_REDIS_TIMEOUT`, `CHOKEPOINT_REDIS_POOL_SIZE` |
| Yakalama | `CHOKEPOINT_CAPTURE` (varsayılan kapalı, Compose'da açık), `CHOKEPOINT_CAPTURE_CAPACITY` (1000), `CHOKEPOINT_CAPTURE_BODY_LIMIT` (65536), `CHOKEPOINT_CAPTURE_HEADER_LIMIT` (16384), `CHOKEPOINT_CAPTURE_SQLITE` (kalıcı dosya; Compose'da `-f deploy/docker-compose.capture-sqlite.yml` ekleyin), `CHOKEPOINT_CAPTURE_REDACT`, `CHOKEPOINT_CAPTURE_REDACT_QUERY` |
| Yük üreteci | `CHOKEPOINT_LOADGEN` (`auto`: yalnızca yönetim token'ı varsa açık; Compose, yönetim portu loopback'te olduğu için `true` yapar), `CHOKEPOINT_LOADGEN_TARGETS`, `CHOKEPOINT_LOADGEN_MAX_RPS` (5000), `_MAX_CONCURRENCY` (1000), `_MAX_DURATION` (10m), `_MAX_RUNS` (1), `_HISTORY` (20) |
| Telemetri | `OTEL_EXPORTER_OTLP_ENDPOINT` (boşsa izleme ve metrik gönderimi kapalı), `OTEL_SERVICE_NAME`, `OTEL_TRACES_SAMPLER` ve `OTEL_TRACES_SAMPLER_ARG` (varsayılan: her istek izlenir), `LOG_LEVEL` |

Compose demosundaki gibi yakalama açık ve yönetim token'ı yokken, yönetim adresine ulaşabilen herkes yakalamaları okuyabilir: trafik önemliyse `CHOKEPOINT_ADMIN_TOKEN` ayarlayın. Pano yönetim API'sine `CHOKEPOINT_ADMIN_URL` ve aynı token ile ulaşır.

Pano (`web`) kendi ortam değişkenlerini okur:

| Değişken | Anlamı |
|---|---|
| `CHOKEPOINT_ADMIN_URL` | Yönetim API'si adresi (`http://127.0.0.1:8081`; imajda `http://proxy:8081`) |
| `CHOKEPOINT_ADMIN_TOKEN` | Her yönetim çağrısına sunucu tarafında eklenir, tarayıcıya hiç gönderilmez. Sunucu loopback dışında dinlerken ve ne `CHOKEPOINT_WEB_HOSTS` ne `CHOKEPOINT_WEB_ORIGINS` ayarlıyken eklenmez, günlüğe bir hata yazılır: panonun kendi denetimleri tarayıcıları durdurur, `Host: localhost` gönderen programları değil |
| `HOSTNAME`, `PORT` | Dinleme adresi ve portu. `pnpm start` ve `pnpm dev`, `-H` başka bir adres vermedikçe `127.0.0.1` üzerinde dinler; bağımsız sunucu ve imaj `0.0.0.0` üzerinde dinler |
| `CHOKEPOINT_WEB_HOSTS` | `localhost`, `127.0.0.1` ve `::1` dışında yanıt verilen host adları (`*.example.com` kalıplarına izin var; `*`, tek etiketli ve genel sonek joker karakterleri reddedilir) |
| `CHOKEPOINT_WEB_ORIGINS` | `Host`'u yeniden yazan bir ters vekilin arkasında tarayıcıların kullandığı genel origin'ler |
| `CHOKEPOINT_WEB_IN_CONTAINER` | İmaj `1` yapar: konteynerde sunucuya kimin ulaşacağına port eşlemesi karar verir, bu yüzden yukarıdaki loopback koşulu uygulanmaz. Compose yalnızca `127.0.0.1:3000` yayımlar |
| `CHOKEPOINT_PROMETHEUS_URL` | İsteğe bağlı: akış tuvalindeki sınırlayıcı, hata, devre kesici, yeniden deneme ve hedge rakamları |
| `CHOKEPOINT_PROXY_URL` | "Copy as curl" komutunun hedeflediği veri düzlemi adresi (yakalanan `Host` asla değil) |

Aktarılan yönetim okumaları `Sec-Fetch-Site: same-origin` ya da `none` ister; `Sec-Fetch-Site` göndermeyen bir istemciye yalnızca loopback `Host` üzerinde yanıt verilir. Yazmalar JSON gövdeli, aynı origin'den bir istek ister. "Copy as curl" bir bash komutu (sh, bash, zsh) ve bir PowerShell komutu (`curl.exe`) sunar; ikisi de cmd.exe için değildir.

## Testler ve kalite kapıları

| Kapı | Komut | Ne çalıştırır |
|---|---|---|
| Go biçim | `gofmt -l engine` | Biçimlenmemiş bir Go dosyası varsa başarısız olur |
| Go lint | `golangci-lint run ./...` (`engine` içinde) | Modül için yapılandırılmış linter'lar |
| Go testleri | `go test -race ./...` (`engine` içinde) | Yarış dedektörü ve `goleak` ile birim, özellik ve fuzz tohum testleri |
| web lint | `pnpm lint` ve `pnpm format:check` (`web` içinde) | ESLint ve Prettier |
| web tipleri | `pnpm typecheck` (`web` içinde) | `tsc --noEmit`, katı |
| web testleri | `pnpm test` (`web` içinde) | Vitest bileşen testleri |
| web derleme | `pnpm build` (`web` içinde) | Next.js üretim derlemesi |
| duman | `docker compose -f deploy/docker-compose.yml up -d --build --wait`, ardından aşağıdaki betikler | Tüm yığın uçtan uca |

Sınırlayıcıların tohumlu rastgele varış desenleri üzerinde özellik testleri var ("hiçbir pencerede sınır artı patlamadan fazlasını kabul etmez"); Redis testleri `CHOKEPOINT_TEST_REDIS` ile adı verilen gerçek bir Redis'e karşı çalışır (CI bir tane başlatır), değişken boşsa atlanır. Yeniden deneme bütçesinin, kırılma noktası tespitinin ve JSON farkının özellik ya da fuzz testleri var; kural kümesinin JSON Şeması kural modelinden üretilir ve ikisi ayrışırsa bir test başarısız olur.

### CI

Pull request'ler ve `main`'e gönderimler `ci.yml`'i çalıştırır: `engine` (gofmt denetimi, golangci-lint, Redis ile `go test -race ./...`), `web` (kurulum, lint, biçim denetimi, tip denetimi, testler, derleme), `images` (engine ve web imajlarının Docker derlemesi) ve `smoke` (`--wait` ile ayağa kalkan Compose yığını, ardından `scripts/smoke.sh`, yakalama ve yeniden oynatma demosu, SLO aşımını raporlaması gereken 15 saniyelik yük rampası ve bir isteği Tempo'da vekilden upstream'e kadar izleyen, her Grafana panel sorgusunu ve Prometheus'taki exemplar'ları denetleyen `scripts/trace-check.sh`). Pull request yalnızca CI yeşilken birleştirilir. Ölçümler ayrı `bench` iş akışında, istek üzerine ve haftalık çalışır, hiçbir zaman pull request kapısı değildir ve sonuç dosyalarını yükler.

## Kıyaslamalar

[`scripts/`](scripts) içindeki betiklerle tek bir geliştirme makinesinde kaydedildi: AMD Ryzen 5 7600 (6 çekirdek, 12 iş parçacığı), Linux 6.18 (WSL2, x86_64), 12 CPU görünen konteynerler, Go 1.24.13. Yük üreteci, vekil ve upstream'ler makineyi paylaşır; bu yüzden rakamlar yapılandırmaları karşılaştırır, kapasite iddiası değildir. Yöntem ve uyarılar: [ADR-0002](docs/adr/0002-benchmark-methodology.md); tarihi ve komutuyla her sonuç dosyası: [docs/benchmarks](docs/benchmarks/README.md).

| Ne | Sonuç | Ayrıntı |
|---|---|---|
| Vekil ek yükü, eklenen gecikme (gecikmesiz upstream, 8 bağlantı) | p50 **+0,250 ms**, p99 **+0,623 ms** | [P1 iletim](docs/benchmarks/p1-forwarding.md) |
| Doğrudan çağrıya göre verim, 2 ms upstream, 64 bağlantı (kapı ≤ %15) | **%12,9** düşük (20.690'a karşı 23.752 istek/sn): GEÇTİ | [P1 iletim](docs/benchmarks/p1-forwarding.md) |
| Çekirdek başına en yüksek verim (vekil `GOMAXPROCS=1`) | **14.451 istek/sn** | [P1 iletim](docs/benchmarks/p1-forwarding.md) |
| İzleme maliyeti (P1 kapısı, her istek izlenip gönderilirken) | izleme kapalı: ölçülebilir maliyet yok (P1 kapısı %12,0 ve %10,4: GEÇTİ); her istek izlenirken **4 ile 18 puan** daha fazla verim kaybı (doğrudana göre %18,8 ile %28,8 düşük), çekirdek başına **%20 ile %27** daha az, p99 +1,0 ile +1,2 ms | [P6 izleme ek yükü](docs/benchmarks/p6-tracing-overhead.md) |
| 100 istek/sn'yi Redis'te paylaşan iki kopyanın sınırlayıcı doğruluğu (kapı ±%5) | düzenli varışta **100,00 istek/sn**, Poisson'da **99,97 istek/sn**: GEÇTİ | [P2 sınırlayıcı doğruluğu](docs/benchmarks/p2-limiter-accuracy.md) |
| 2000 istek/sn altında sıcak yenileme (kapı: sıfır 5xx) | 159 ve 1999 kural değişikliğiyle 80.000 isteğin 80.000'i 200: GEÇTİ | [P3 sıcak yenileme](docs/benchmarks/p3-hot-reload.md) |
| Yakalama ek yükü (her istek yakalanırken P1 kapısı) | bellekte **%12,8**, SQLite ile %12,5; yakalama kapalıyken %12,1: GEÇTİ | [P4 yakalama ek yükü](docs/benchmarks/p4-capture-overhead.md) |
| 500 ile 5000 istek/sn arasında vegeta v12.12.0'a karşı yük üreteci | hız **%0,01** içinde, servis süresi p50/p90/p99 yaklaşık **%1** içinde | [P5 yük üreteci doğruluğu](docs/benchmarks/p5-loadgen-accuracy.md) |
| Bozulan upstream'in kırılma noktası (50'den 800 istek/sn'ye rampa) | p99, sunulan **378 istek/sn**'de 250 ms'yi aşar; dirsek 378 istek/sn, SLO içinde sürdürülen en yüksek hız 341 istek/sn | [P5 bozulan rampa](docs/benchmarks/p5-degrading-ramp.md) |
| %2 / 300 ms kuyruğa karşı p95'ten sonra hedging | p99 **301 → 23 ms**, p99.9 **302 → 24 ms**, upstream'e **+%5,0** yük | [M7 hedging](docs/benchmarks/m7-hedging.md) |
| Ölü bir upstream'e karşı yeniden denemeler | bütçeyle **+%2,9** upstream yükü, bütçesiz +%200 | [M7 hedging](docs/benchmarks/m7-hedging.md) |

![Hedging ile ve hedging olmadan yüzdeliğe göre gecikme](docs/benchmarks/m7-hedging.svg)

Gecikmesiz upstream'deki verim oranı (P1 tablosunda %42) çoğunlukla vekil maliyetini değil, fazladan ağ sıçramasını ölçer: hiç iş yapmayan bir upstream'de vekilden geçen her istek iki bağlantıdan geçerken doğrudan çağrı birinden geçer. Bu yüzden kapı 2 ms servis süreli bir upstream kullanır; gecikmesiz rakam sıçramanın maliyeti görünür kalsın diye yayımlanır.

**Yeniden üretme:** depo kökünden `scripts/bench-p1.sh` (izlemeli koşu için `OTLP_ENDPOINT` ekleyin), `scripts/bench-p2-limiter.sh`, `scripts/bench-p3-reload.sh`, `scripts/bench-p4-capture.sh`, `scripts/bench-p5-loadgen.sh`, `scripts/demo-p5.sh --compose` ve `scripts/bench-m7.sh`. Her biri kendi sonuç dosyasını yeniden yazar ve kapısı başarısız olursa sıfırdan farklı kodla çıkar. `bench` iş akışı P1'i (izlemeli ve izlemesiz), P2'yi, P3'ü ve P5 rampasını haftalık çalıştırır.

## Tasarım kararları

| ADR | Karar |
|---|---|
| [0001](docs/adr/0001-own-forwarding-loop.md) | `httputil.ReverseProxy` yerine `net/http` üzerinde kendi iletim döngüsü |
| [0002](docs/adr/0002-benchmark-methodology.md) | Ölçüm yöntemi: ek yük kapısı gerçek servis süreli bir upstream kullanır |
| [0003](docs/adr/0003-sliding-window-rate-limit.md) | Redis'te ağırlıklı kayan pencere sayacı, tek Lua gidiş-dönüşü, yerel yedek |
| [0004](docs/adr/0004-versioned-rules-hot-reload.md) | Atomik geçirilen sürümlü kurallar, değişmeyen rotalarda durum korunur |
| [0005](docs/adr/0005-capture-and-replay.md) | Saklamadan önce maskeleyen yakalama, yalnızca vekilin kendi zincirinden yeniden oynatma |
| [0006](docs/adr/0006-coordinated-omission.md) | Planlanan gönderim anından ölçülen açık modelli yük (coordinated omission) |
| [0007](docs/adr/0007-breaking-point-detection.md) | Kırılma noktası: goodput'un sunulan hıza göre dirseği |
| [0008](docs/adr/0008-retry-budgets-and-hedging.md) | Başarılarla beslenen yeniden deneme bütçeleri, bir gecikme yüzdeliğinden sonra hedging |

## Proje durumu

| Faz | Kapsam | Durum |
|---|---|---|
| P0 | İskelet: Go modülü, Next.js pano kabuğu, demo upstream'ler ve gözlemlenebilirlikle Compose yığını, CI | Tamamlandı |
| P1 | İletim çekirdeği: dinleyici, yönlendirici, upstream havuzu, zaman aşımları, akış, başlık temizliği, düzgün kapanış | Tamamlandı |
| P2 | Sınırlayıcılar ve devre kesici: token bucket, Redis kayan penceresi, devre kesici, özellik testleri | Tamamlandı |
| P3 | İstatistik ve yönetim: rota başına istatistik motoru, yönetim REST ve WebSocket, sıcak yenilenen sürümlü kurallar | Tamamlandı |
| P4 | Yakalama ve yeniden oynatma: yakalama halkası, süzgeçler, düzenleyip yeniden oynatma, yanıt farkı | Tamamlandı |
| P5 | Hata enjeksiyonu ve yük üreteci: gecikme, durum ve düşürme hataları, açık ve kapalı modeller, rampalar, koşu raporları | Tamamlandı |
| P6 | Pano ve gözlemlenebilirlik: trafik duvarı, histogramlar, kural düzenleyici, yük koşusu görünümü, vekilden geçen izler, Grafana panosu, demo kaydı, kıyaslamalar | Tamamlandı |
| M3 | Kırılma noktası tespiti: goodput dirseği, SLO içinde sürdürülebilir en yüksek hız | Tamamlandı |
| M4 | Karşılaştırmalı raporlar: iki yük koşusu yan yana, JSON ve kendi içinde tam HTML | Tamamlandı |
| M7 | Yeniden deneme bütçeleri ve hedging: bütçeli yeniden denemeler, rotanın p95'inden sonra hedge istekleri, kuyruk gecikmesi ölçümü | Tamamlandı |

Güncel faz, açık pull request, son CI sonucu ve sonraki adım [docs/STATUS.md](docs/STATUS.md) içinde izlenir.

### Bilinen sınırlamalar

- **Kopya başına tek süreç:** kural sürümleri, yük koşusu raporları ve bellekteki yakalamalar süreçte yaşar; yönetim API'siyle yapılan değişiklikler yeniden başlatmada kaybolur ve yalnızca isteği alan kopyaya uygulanır. Yük koşuları vekilin CPU'sunu paylaşır.
- **Yakalanmayanlar:** sınırlayıcı ya da devre kesicinin reddettiği istekler sayılır ve izlenir ama yakalanmaz; maskeleme gövdeleri ve yolları değil, başlıkları ve sorgu parametrelerini kapsar.
- **Yalnızca HTTP/1.1:** HTTP/2, gRPC ve HTTPS araya girme çekirdek kapsamın dışında.
- **Tek makineden ölçümler:** rakamlar yükün, vekilin ve upstream'lerin CPU'ları paylaştığı bir geliştirme makinesinde yapılandırmaları karşılaştırır.

## Proje yapısı

```text
Chokepoint/
├── engine/                Go modülü: cmd/chokepoint (vekil, yönetim API'si, yük üreteci), cmd/upstream, cmd/bench, internal/ paketleri
├── web/                   Next.js panosu
├── deploy/
│   ├── docker-compose.yml Tek komutluk yığın
│   ├── chokepoint/        Varsayılan kural dosyası
│   ├── bench/             Ölçümler için Compose dosyaları ve kurallar
│   └── observability/     OpenTelemetry Collector, Prometheus, Tempo, Grafana hazırlığı ve panosu
├── scripts/               Duman testi, demolar, iz denetimi, ölçümler, bağlantı denetimi
├── docs/                  Mimari, API, gözlemlenebilirlik, ADR'ler, ölçümler, durum, görseller
└── .github/workflows/     CI ve ölçümler
```

## Belgeler

| Belge | İçerik |
|---|---|
| [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) | Bileşen ve istek sırası diyagramları, paketler, kural modeli, temel mühendislik sorunları |
| [docs/api.md](docs/api.md) | Yönetim API'si: kurallar, şema, sürümler, geri alma, istatistikler, WebSocket akışı, yakalamalar, yeniden oynatma ve fark, hatalar, yeniden denemeler ve hedging, yük koşuları, kimlik doğrulama |
| [docs/observability.md](docs/observability.md) | İzler (span'ler, öznitelikler, olaylar, sonuçlar), metrikler, Grafana panosu, uçtan uca iz denetimi |
| [docs/adr/](docs/adr/) | 0001'den 0008'e mimari karar kayıtları (bkz. [Tasarım kararları](#tasarım-kararları)) |
| [docs/benchmarks/](docs/benchmarks/README.md) | Yöntemi, tarihi ve komutuyla kaydedilmiş her ölçüm |
| [docs/STATUS.md](docs/STATUS.md) | Güncel faz, açık pull request, son CI sonucu, sonraki adım, her fazın getirdikleri |

## Lisans

[MIT Lisansı](LICENSE) ile yayımlanmıştır.
