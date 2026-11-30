# GophProfile

Сервис аватарок пользователей: загрузка, хранение, обработка и раздача изображений через REST API и веб-интерфейс. Оригинал сохраняется сразу, миниатюры 100×100 и 300×300 строит фоновый воркер, удалённые аватары убираются из хранилища асинхронно.

## Архитектура

```
                   ┌──────────────────────── server ─────────────────────────┐
  клиент ──HTTP──▶ │ handlers (chi) ──▶ service ──▶ repository ──▶ PostgreSQL │
  браузер          │                       └──▶ storage ─────▶ MinIO (S3)    │
                   │ relay ◀── таблица outbox в PostgreSQL                   │
                   │   └──▶ broker ──┐                                       │
                   └─────────────────┼───────────────────────────────────────┘
                                     ▼
                     RabbitMQ  avatars.exchange (topic)
                       avatar.uploaded ─┐   avatar.deleted
                       avatar.process  ─┤          │
                                        ▼          ▼
                       avatars.processing   avatars.deletion
                                        │          │
                   ┌─────── worker ─────┼──────────┼────────────────────┐
                   │ worker ──▶ service.Processor ──▶ PostgreSQL, MinIO │
                   └────────────────────────────────────────────────────┘
                     сообщения, не обработанные после всех попыток ──▶ avatars.dlx ──▶ avatars.dlq
```

Слои (`internal/`):

- `domain` — сущность аватара, статусы, размеры и форматы, события, ошибки. Без зависимостей.
- `service` — сценарии: загрузка, выдача (в том числе конвертация и ресайз на лету), удаление, обработка событий воркером. Работает через интерфейсы из `service/ports.go`.
- `handlers` — REST API, веб-интерфейс, middleware безопасности.
- `health` — `/health` (зависимости), `/livez` (процесс жив) и `/readyz` (зависимости и признак остановки); у воркера `/livez` и `/readyz` на порту метрик.
- `repository/postgres`, `storage/s3`, `broker/rabbitmq` — адаптеры к PostgreSQL (pgx, миграции golang-migrate встроены в бинарник), MinIO (minio-go) и RabbitMQ (amqp091-go).
- `imaging` — определение формата по magic bytes, декодирование, ресайз, кодирование JPEG/PNG/WebP.
- `worker` — разбор сообщений, повторные попытки с экспоненциальным backoff, отправка в DLQ.

Поток событий:

1. `POST /api/v1/avatars` проверяет файл, создаёт запись (`upload_status=uploading`), кладёт оригинал в `originals/{id}.{ext}`, затем в одной транзакции отмечает `uploaded` и кладёт событие `avatar.uploaded` в таблицу `outbox`. Клиент сразу получает 201 со статусом `processing`. Если транзакция не прошла, оригинал удаляется из MinIO, а запись помечается `failed`.
2. Воркер берёт сообщение из `avatars.processing`, строит миниатюры `thumbnails/{id}/{size}.jpg`, в одной транзакции сохраняет ключи, ставит `processing_status=completed` и записывает id сообщения в `processed_messages` — повторная доставка того же сообщения ничего не делает.
3. Ошибка обработки повторяется до `WORKER_MAX_RETRIES` раз с задержкой 0.5 с, 1 с, 2 с… (не больше 30 с). После последней попытки статус становится `failed`, сообщение уходит в `avatars.dlq`. Битое сообщение отправляется в DLQ сразу.
4. `DELETE` в одной транзакции помечает запись удалённой (`deleted_at`) и кладёт в `outbox` событие `avatar.deleted` с ключами файлов; воркер удаляет объекты из MinIO, только если запись действительно помечена удалённой. Если аватар удалили во время обработки, воркер убирает уже созданные миниатюры.

События отправляет в RabbitMQ relay внутри сервера (transactional outbox): раз в секунду он забирает из `outbox` пачку событий (`FOR UPDATE SKIP LOCKED`, так что несколько реплик сервера не мешают друг другу), публикует их с подтверждением брокера и удаляет отправленные. Если RabbitMQ недоступен, события ждут в таблице и уходят после восстановления связи, поэтому аватар не может навсегда остаться в `processing` из-за потерянного события. Доставка «хотя бы один раз»: id строки outbox становится `message_id`, и воркер отбрасывает повторы по `processed_messages`.

Пока миниатюр нет, `?size=100x100` отдаётся ресайзом оригинала на лету. В списке аватаров только успешно загруженные записи.

Сервер сам отправляет только `avatar.uploaded` и `avatar.deleted`. Пересобрать миниатюры можно вручную: отправить в `avatars.exchange` с ключом `avatar.process` и новым UUID в `message_id` событие `{"avatar_id":"…","operations":[{"type":"resize","size":"100x100"}]}`, например из management UI RabbitMQ (http://localhost:15672).

## Запуск в Docker

```sh
make env                       # .env из .env.example со случайными паролями
docker compose up --build -d   # или make up
```

Логины и пароли PostgreSQL, RabbitMQ и MinIO задаются только в `.env` (он не коммитится), без них `docker compose` не запустится. Пароли можно вписать в `.env` и вручную, но они попадают в URL подключения, поэтому должны быть URL-safe. PostgreSQL и RabbitMQ запоминают учётные данные при первом запуске, поэтому после их смены тома нужно пересоздать: `docker compose down -v`.

`.env`, созданный до появления стека наблюдаемости, нужно дополнить строками `GRAFANA_ADMIN_PASSWORD=<пароль>` и `OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4317` из `.env.example`: `make env` не перезаписывает существующий файл, а Compose без пароля Grafana не запустится.

Поднимаются server (`http://localhost:8080`), worker, PostgreSQL, RabbitMQ (management — `http://localhost:15672`) и MinIO (консоль — `http://localhost:9001`). Server и worker собираются в один образ из `docker/Dockerfile`. При потере соединения с RabbitMQ оба процесса завершаются, и Compose перезапускает их. Логи — `make logs`, остановка — `make down`. Вместе с сервисом поднимается стек наблюдаемости, см. [Наблюдаемость](#наблюдаемость).

Образ один для server, worker и migrate, работает от UID/GID 10001 и не пишет на диск, поэтому запускается с `--read-only`. CI собирает образ на каждый PR и публикует в `ghcr.io/magicelemental11/gophprofile` с тегами `<sha>` (push в `main`) и `<tag>` (теги `v*`).

MinIO запускается из образа `pgsty/minio` — официальные образы MinIO больше не публикуются.

## Запуск в Kubernetes

Локальный кластер — Kubernetes из Docker Desktop (4.90, Kubernetes 1.36.1, режим kind, один узел): Settings → Kubernetes → Enable Kubernetes. Docker Desktop нужно дать не меньше 4 CPU и 8 ГБ памяти (Settings → Resources): kube-prometheus-stack прожорлив. Нужны `kubectl` и `helm`. Перед первым запуском выполните `make env`, чтобы создать `.env` с паролем Grafana (если файла ещё нет). В кластере уже есть StorageClass `standard` и сеть kindnet, которая применяет NetworkPolicy; pod CIDR — `10.244.0.0/16`. LoadBalancer-сервисы Docker Desktop отдаёт на `localhost`, а `gophprofile.localhost` резолвится в 127.0.0.1 без правки `/etc/hosts`.

```sh
make k8s-up       # всё по порядку
make k8s-status   # поды, сервисы, ingress, HPA, PVC
make k8s-down     # удалить релизы приложения и зависимостей
```

| Цель | Что делает |
|---|---|
| `k8s-ingress` | ingress-nginx 4.15.1 в namespace `ingress-nginx` (`deploy/k8s/ingress-nginx-values.yaml`): Service типа LoadBalancer на `localhost:80/443`, `externalTrafficPolicy: Local`, snippet-аннотации запрещены, метрики контроллера включены |
| `k8s-metrics` | metrics-server 3.14.0 в `kube-system` — нужен HPA, в Docker Desktop его нет |
| `k8s-namespace` | namespace `gophprofile` и `gophprofile-deps` с Pod Security Admission `restricted` (`deploy/k8s/namespace.yaml`) |
| `k8s-image` | собирает `gophprofile:<версия>` и загружает его в узел кластера (`ctr images import`): кластер Docker Desktop в режиме kind не видит образы из классического хранилища Docker |
| `k8s-deps` | PostgreSQL, RabbitMQ и MinIO чартом `deploy/helm/gophprofile-deps` в namespace `gophprofile-deps` |
| `k8s-deploy` | приложение чартом `deploy/helm/gophprofile` с `values-dev.yaml` |
| `k8s-monitoring` | kube-prometheus-stack 94.2.0 в namespace `monitoring`; устанавливается первым, так как остальным релизам нужны его CRD |

Цели, которые обращаются к кластеру, проверяют текущий kube-контекст и падают, если он не `docker-desktop`, чтобы не задеплоить в чужой кластер. Для другого кластера переключите контекст (`kubectl config use-context <контекст>`) и передайте `KUBE_CONTEXT=<контекст>`. `k8s-image` без контейнера узла `desktop-control-plane` только собирает образ и предупреждает, что не загрузил его в кластер. После `make k8s-ingress` `curl http://gophprofile.localhost/` отвечает 404 от nginx — контроллер работает, Ingress приложения ещё не создан.

Проект ingress-nginx закрыт в марте 2026 года, 4.15.1 — его последний чарт. Он оставлен, потому что ТЗ задаёт аннотации `nginx.ingress.kubernetes.io/*`.

### Зависимости в кластере

Чарт `deploy/helm/gophprofile-deps` поднимает для dev-окружения те же PostgreSQL 17, RabbitMQ 4 (management и `rabbitmq_prometheus`) и MinIO, что и Compose: у каждого StatefulSet с PVC (StorageClass `standard`), headless Service и обычный Service. Каждый компонент выключается флагом `postgres.enabled`, `rabbitmq.enabled`, `minio.enabled` — например, когда в продакшене БД и брокер внешние. Зависимости живут в отдельном релизе и namespace, потому что Job миграций приложения — хук `pre-install`, и Postgres из того же релиза к его запуску ещё не существовал бы.

| Сервис | Адрес в кластере | Порты |
|---|---|---|
| PostgreSQL | `gophprofile-deps-postgres.gophprofile-deps:5432` | база `gophprofile` |
| RabbitMQ | `gophprofile-deps-rabbitmq.gophprofile-deps:5672` | 15672 — management, 15692 — метрики |
| MinIO | `gophprofile-deps-minio.gophprofile-deps:9000` | 9001 — консоль, метрики на `/minio/v2/metrics/cluster` |

Учётные данные — Secret `gophprofile-deps` с ключами `postgres-user`, `postgres-password`, `rabbitmq-user`, `rabbitmq-password`, `minio-root-user`, `minio-root-password`. Пароли чарт генерирует при первой установке, при `helm upgrade` берёт существующие из Secret, а явные `--set auth.postgresPassword=...` и т. п. имеют приоритет. Secret помечен `helm.sh/resource-policy: keep` и, как и PVC, переживает `helm uninstall`: данные в томах инициализированы этими паролями. Чтобы начать с чистого листа, удалите namespace: `kubectl delete namespace gophprofile-deps`.

Все поды работают non-root под PSA `restricted`, с `readOnlyRootFilesystem` и записью только в тома: postgres — UID 70, rabbitmq — 100 (пользователи alpine-образов), MinIO — 1000. Тома local-path принадлежат root, поэтому `PGDATA` — подкаталог тома: каталог данных создаёт сам postgres.

NetworkPolicy запрещают весь входящий и исходящий трафик подов зависимостей, кроме DNS и явных разрешений: Postgres 5432 — от подов server, worker и migrate, RabbitMQ 5672 и MinIO 9000 — от server и worker из namespace `gophprofile` (метки `app.kubernetes.io/name: gophprofile` и `app.kubernetes.io/component`); RabbitMQ 15692 и MinIO 9000 — из namespace `monitoring` (у MinIO метрики на том же порту, что и S3 API). Management UI RabbitMQ и консоль MinIO снаружи закрыты, они доступны только через `kubectl port-forward`, который NetworkPolicy не затрагивает:

```sh
kubectl -n gophprofile-deps port-forward svc/gophprofile-deps-rabbitmq 15672   # http://localhost:15672
kubectl -n gophprofile-deps port-forward svc/gophprofile-deps-minio 9001        # http://localhost:9001
kubectl -n gophprofile-deps get secret gophprofile-deps -o jsonpath='{.data.rabbitmq-password}' | base64 -d
```

`make k8s-deps` включает ServiceMonitor для RabbitMQ и MinIO (`--set metrics.serviceMonitor.enabled=true`). При ручной установке зависимостей без kube-prometheus-stack этот флаг не нужен.

### Приложение в кластере

Чарт `deploy/helm/gophprofile` разворачивает в namespace `gophprofile` Deployment сервера (Service `gophprofile-server`, порты `http` 80 → 8080 и `metrics` 9091) и воркера (Service `gophprofile-worker` только с портом `metrics` 9092), Ingress на `gophprofile.localhost`, ConfigMap, Secret и по ServiceAccount на компонент без токена API. Полный набор манифестов показывает `helm template gophprofile deploy/helm/gophprofile -f deploy/helm/gophprofile/values-dev.yaml --dry-run=server`.

```sh
make k8s-image k8s-deploy
curl http://gophprofile.localhost/health
curl -F file=@avatar.png -H 'X-User-ID: user-1' http://gophprofile.localhost/api/v1/avatars
```

Несекретные настройки лежат в `config` в values: ключи — сразу имена переменных окружения, поды получают их через `envFrom`, пустые значения в ConfigMap не попадают (приложение отвергает заданную, но пустую переменную). Secret содержит `DATABASE_DSN`, `AMQP_URL`, `S3_ACCESS_KEY` и `S3_SECRET_KEY` — имена переменных, которые читает код. В dev (`secret.fromDeps.enabled`) чарт при установке читает через `lookup` Secret `gophprofile-deps` из namespace зависимостей и собирает из него DSN и URL: под не может сослаться на Secret из другого namespace. Явные `secret.databaseDSN` и т. п. имеют приоритет, а с `secret.existingSecret` чарт свой Secret не создаёт. Если ничего из этого не задано, установка падает с подсказкой. Аннотации `checksum/config` и `checksum/secret` перезапускают поды при смене настроек.

Пробы: startup и liveness — `/livez`, readiness — `/readyz` (у воркера на порту метрик). Сервер обновляется с `maxUnavailable: 0`, `terminationGracePeriodSeconds` — 30 с у сервера (5 с задержки и 15 с на дослушивание запросов) и 60 с у воркера. Все поды non-root (UID 10001) с `readOnlyRootFilesystem` и emptyDir на `/tmp`.

Память. Каждая загрузка полностью декодируется для проверки, изображение 8000×8000 занимает в памяти около 256 МБ: две одновременные загрузки в один под дали пик около 510 МБ, три — около 750 МБ. Поэтому лимит памяти сервера — 1 ГБ вместо 512 МБ из ТЗ, у воркера тоже 1 ГБ при `WORKER_PREFETCH=2`. `GOMEMLIMIT` (800 МБ) задаёт сборщику мусора мягкий предел ниже лимита контейнера, иначе куча растёт вдвое от живых данных и под убивает OOM: без него воркер падал уже на двух больших изображениях. Четыре одновременные загрузки 8000×8000 в один под сервера по-прежнему превысят лимит.

Ingress разрешает тело запроса до 11 МБ (`proxy-body-size: 11m`): с `10m` из ТЗ nginx отвечает 413 на файл ровно 10 МБ, потому что multipart-обёртка добавляет к нему несколько сотен байт. Лимит 10 МБ на сам файл проверяет приложение. `TRUSTED_PROXIES` в dev — pod CIDR `10.244.0.0/16`, так что сервер берёт адрес клиента из `X-Forwarded-For` контроллера. На Docker Desktop адрес хоста всё равно не доходит: LoadBalancer подменяет его адресом Docker-сети (`172.26.0.2` в `client_ip` логов), поэтому все запросы с машины разработчика попадают в один бакет rate limiting.

### Масштабирование

HPA (`autoscaling/v2`) держит сервер в пределах `server.autoscaling.minReplicas`–`maxReplicas` (2–10 по умолчанию и в prod, 2–4 в dev) по CPU 70% и памяти 80% от requests, воркер — 1–4 (2–6 в prod, 1–2 в dev) только по CPU: миниатюры упираются в процессор. Масштабирование вверх без задержки — до удвоения или +4 пода каждые 15 с, вниз — после 5 минут стабильно низкой нагрузки. Пока HPA включён, чарт не задаёт `replicas` у Deployment, иначе каждый `helm upgrade` сбрасывал бы число подов. Первый upgrade, который убирает это поле, один раз оставляет Deployment с одним подом, пока HPA не вернёт минимум (секунды).

Память как метрика для Go-сервиса — компромисс ТЗ. HPA считает процент от requests (128 МБ, в dev 64 МБ), а не от лимита 1 ГБ, поэтому одна загрузка большого изображения (до ~256 МБ на декодирование) уводит под далеко за 80%. Рантайм отдаёт освободившуюся кучу системе медленно, и после всплеска больших загрузок HPA держит реплики дольше, чем нужно по реальной нагрузке. Без `server.goMemLimit` чарт выставляет `GOMEMLIMIT` равным лимиту памяти контейнера через downward API (`resourceFieldRef`).

PodDisruptionBudget (`maxUnavailable: 1`, в prod `minAvailable: 1`) не даёт drain узла снять все поды разом. `topologySpreadConstraints` разносят поды по узлам (`kubernetes.io/hostname`), в prod ещё и по зонам; с `whenUnsatisfiable: ScheduleAnyway` единственный узел Docker Desktop планированию не мешает.

Каждый под получает `POD_NAME` через downward API: имя пода есть в каждой строке лога (поле `pod`) и в ресурсе трейсов (`k8s.pod.name`, через `OTEL_RESOURCE_ATTRIBUTES`).

```sh
make k8s-load                                       # 5 минут нагрузки через ingress
kubectl -n gophprofile get hpa -w                   # в другом терминале
kubectl -n gophprofile top pods
```

`scripts/k8s-load.sh` (`BASE_URL`, `DURATION`, `WORKERS`, `RATE`) загружает аватар каждые 7 с и параллельно читает миниатюры, оригиналы и метаданные, в конце печатает число ответов по кодам. Все запросы идут с одного IP, а каждая реплика ограничивает его 100 запросами в секунду и 10 загрузками в минуту. Темп по умолчанию (5 читателей по 40 запросов в секунду, на деле ~180) укладывается в лимит уже на двух репликах, так что нагрузка обслуживается, а не отбивается 429.

Прогон в Docker Desktop с `values-dev.yaml`: при темпе по умолчанию CPU сервера поднимается до 83–96% от requests, и за минуту HPA добавляет третий под, после чего держится около 60–70%. С `WORKERS=8` HPA доходит до максимума dev (4 пода, CPU до 108%), но первые секунды на двух подах часть запросов получает 429. `kubectl rollout restart deploy/gophprofile-server` под нагрузкой проходит без единого 5xx (63 542 ответа 200, 42 загрузки 201 за 5 минут; 429 — только в начале, на двух подах при 6 читателях). Через 5 минут после остановки нагрузки HPA возвращает сервер к двум подам.

ingress-nginx балансирует по endpoints подов, а не по ClusterIP Service, поэтому keep-alive соединения контроллера не прибивают трафик к одному поду. Поды под нагрузкой получают одинаковый rate (запросов в секунду, по счётчику `http_requests_total` каждого пода):

```
13:01:54  scbhv=106 w26fg=106
13:02:24  scbhv=92  w26fg=92  sg8t6=new     # HPA добавил третий под
13:02:39  scbhv=71  w26fg=71  sg8t6=71
13:06:57  4v2wm=17  cdjkm=17  jl45c=17  mhh4q=17
```

### Безопасность в кластере

Namespace `gophprofile` и `gophprofile-deps` помечены Pod Security Admission `enforce: restricted`, и поды проходят его без предупреждений: `runAsNonRoot`, UID и GID 10001 (в Dockerfile пользователь задан числом, иначе kubelet не может проверить `runAsNonRoot`), `readOnlyRootFilesystem`, `allowPrivilegeEscalation: false`, `capabilities.drop: [ALL]`, `seccompProfile: RuntimeDefault`.

У server, worker и Job миграций по своему ServiceAccount с `automountServiceAccountToken: false` и на ServiceAccount, и в спецификации пода: токен API в контейнер не монтируется. Role и RoleBinding чарт не создаёт — приложению API кластера не нужен, у ServiceAccount остаются только базовые права, которые кластер выдаёт всем аутентифицированным (discovery и self-review):

```sh
kubectl auth can-i --list -n gophprofile --as=system:serviceaccount:gophprofile:gophprofile-server
```

Учётные данные лежат только в Secret и попадают в server и worker через `envFrom`, в Job миграций — только `DATABASE_DSN` из отдельного Secret-хука. В ConfigMap и аргументах команды их нет. Ошибки подключения к PostgreSQL и RabbitMQ не содержат пароль: pgx маскирует его сам, а у неразобранного AMQP URL сервис отбрасывает сам адрес из текста ошибки (тесты `TestNewErrorHidesPassword`, `TestDialErrorHidesPassword`).

NetworkPolicy (`networkPolicy.enabled`, включены по умолчанию) запрещают подам релиза весь входящий и исходящий трафик, кроме явно разрешённого:

| Под | Входящий | Исходящий |
|---|---|---|
| server | 8080 от подов контроллера ingress-nginx, 9091 из namespace `monitoring` | DNS (`kube-dns` в `kube-system`), PostgreSQL 5432, RabbitMQ 5672, MinIO 9000, OTLP 4317 (если `networkPolicy.egress.otlp.enabled`) |
| worker | 9092 из `monitoring` | то же, что у server |
| migrate | — | DNS, PostgreSQL 5432 |

Адресаты задаются в `networkPolicy.egress.*.to` списком peer-ов NetworkPolicy: в dev это `namespaceSelector` и `podSelector` подов `gophprofile-deps`, в `values-prod.yaml` — `ipBlock` управляемых PostgreSQL и RabbitMQ и интернет без частных сетей для S3 на 443. Схема values не даёт оставить включённое правило с пустым `to` — это разрешило бы весь трафик на порт (пустой селектор вроде `namespaceSelector: {}` по-прежнему означает «все namespace»). Namespace выбираются по встроенной метке `kubernetes.io/metadata.name`. Политика Job миграций — хук с тем же весом, что и его Secret: обычные ресурсы релиза при `pre-install` ещё не созданы. Пробы kubelet NetworkPolicy не режет: в kindnet трафик с узла разрешён, поды Ready. API кластера подам тоже закрыт.

Проверка на Docker Desktop:

```sh
# из чужого namespace сервер и база недоступны: оба запроса — timeout
kubectl run np-check -n default --rm -i --restart=Never --image=busybox:1.36 --command -- sh -c \
  'wget -T 4 -q -O- http://gophprofile-server.gophprofile.svc/livez; nc -w 4 -z gophprofile-deps-postgres.gophprofile-deps.svc 5432 || echo timeout'

# изнутри подов — эфемерный контейнер в сетевом namespace пода; вывод читается через logs
W=$(kubectl -n gophprofile get pod -l app.kubernetes.io/component=worker -o name | head -1)
kubectl -n gophprofile debug $W --profile=restricted --image=busybox:1.36 -- sh -c \
  'nc -w 4 -z gophprofile-deps-postgres.gophprofile-deps.svc 5432 && echo postgres ok; nc -w 4 -z 1.1.1.1 443 || echo internet timeout'
kubectl -n gophprofile logs $W -c <имя debugger-контейнера из вывода>
S=$(kubectl -n gophprofile get pod -l app.kubernetes.io/component=server -o name | head -1)
kubectl -n gophprofile debug $S --profile=restricted --image=busybox:1.36 -- sh -c \
  'nc -w 4 -z gophprofile-deps-postgres.gophprofile-deps.svc 5432 && echo postgres ok; nc -w 4 -z kubernetes.default.svc 443 || echo apiserver timeout'

curl http://gophprofile.localhost/health   # через Ingress — 200, база, брокер и хранилище ok
```

Метрики из namespace `monitoring` отдаются (`wget gophprofile-server.gophprofile.svc:9091/metrics`), а HTTP-порт сервера оттуда закрыт. Отрендеренные манифесты обоих чартов проверяет `make helm-scan` (`trivy config`, падает на HIGH и CRITICAL), он же идёт в CI после `make helm-check`. Оставшиеся замечания уровня MEDIUM — образы не из списка доверенных реестров trivy и эвристика, которая принимает `MAX_UPLOAD_SIZE` в ConfigMap за секрет.

### Мониторинг в кластере

Prometheus Operator подхватывает `ServiceMonitor` и `PrometheusRule` из всех namespace без привязки к метке релиза. В `values-dev.yaml` и `values-prod.yaml` чарта приложения включены `metrics.serviceMonitor.enabled`, `metrics.prometheusRule.enabled` и `metrics.dashboards.enabled`. В Prometheus → Status → Target health должны быть `UP` все реплики server и worker, RabbitMQ (включая `/metrics/detailed` для очередей), MinIO и ingress-nginx. Сбор метрик etcd, controller-manager, scheduler и kube-proxy выключен для локального kind.

Остановите Compose, если он занимает локальные порты, и запустите в отдельных терминалах:

```sh
kubectl -n monitoring port-forward svc/monitoring-grafana 3000:80
kubectl -n monitoring port-forward svc/monitoring-kube-prometheus-prometheus 9090:9090
kubectl -n monitoring port-forward svc/monitoring-kube-prometheus-alertmanager 9093:9093
```

В [Grafana](http://localhost:3000) войдите как `admin` с `GRAFANA_ADMIN_PASSWORD` из `.env` (`make k8s-monitoring` сохраняет его в Secret `grafana-admin`). В папке **GophProfile** — те же четыре дашборда, что в Compose; Service overview и RED фильтруются по namespace и поду, а Service overview показывает запросы по подам и реплики HPA. Панель OpenSearch требует отдельного стека логирования, которого базовая установка в K8s не поднимает. Для состояния кластера используйте встроенные **Kubernetes / Compute Resources / Namespace (Pods)** (выберите `gophprofile`) и **Node Exporter / Nodes**.

[Prometheus](http://localhost:9090/alerts) вычисляет общие правила приложения, а kube-prometheus-stack уже включает `KubePodCrashLooping` и `KubeHpaMaxedOut` (15 минут). В локальном [Alertmanager](http://localhost:9093) алерты видны, но уведомления не отправляются: используется пустой приёмник.

Проверка `ServiceDown` на локальном стенде: `kubectl -n gophprofile scale deployment/gophprofile-worker --replicas=0`, затем дождитесь `firing` в Prometheus (около двух минут). Верните воркер командой `kubectl -n gophprofile scale deployment/gophprofile-worker --replicas=1` и убедитесь, что алерт снят. При нуле реплик HPA не поднимает Deployment сам. Правило использует число доступных реплик, поскольку scrape-цель в этом случае исчезает.

| Запросы по подам и HPA | Метрики подов кластера |
|---|---|
| ![Запросы и HPA](docs/img/k8s-traffic-hpa.png) | ![Ресурсы подов namespace gophprofile](docs/img/k8s-namespace-pods.png) |

## Наблюдаемость

```
 server, worker ──OTLP/gRPC :4317──▶ Jaeger ◀──────────────┐
      │                                                    │ exemplars, trace по ID
      ├── /metrics :9091 ──▶ Prometheus ──▶ Grafana ───────┘
      │   RabbitMQ :15692 ──▶     │  rules          │ логи (плагин OpenSearch)
      │   MinIO :9000     ──▶     ▼                 ▼
      │                     Alertmanager ──webhook──▶ alert-receiver
      │                                                ▲
      └── stdout (JSON) ──fluentd──▶ Fluent Bit ──▶ OpenSearch ──monitor──┘
                                                       ▲
                                         OpenSearch Dashboards (Discover → trace_id → Jaeger)
```

| Сервис | Адрес | Что там |
|---|---|---|
| Jaeger | http://localhost:16686 | Трейсы: HTTP-запрос → сервис → PostgreSQL/S3 → outbox → RabbitMQ → worker; System Architecture — граф зависимостей |
| Prometheus | http://localhost:9090 | Метрики server, worker, RabbitMQ, MinIO, Alertmanager; Status → Targets, Alerts |
| Alertmanager | http://localhost:9093 | Активные алерты и тишины; уведомления уходят webhook-ом в контейнер `alert-receiver` |
| Grafana | http://localhost:3000 | Логин `admin`, пароль — `GRAFANA_ADMIN_PASSWORD` из `.env`; дашборды в папке GophProfile |
| OpenSearch Dashboards | http://localhost:5601 | Логи server и worker: Discover, сохранённые поиски «Ошибки» и «По trace_id», Alerting |

Переменные для наблюдаемости: `OTEL_EXPORTER_OTLP_ENDPOINT` (куда слать трейсы, в Compose `http://jaeger:4317`; пусто — трейсинг выключен), `TRACE_SAMPLE_RATIO` (доля записываемых новых трейсов от 0 до 1, по умолчанию 1), `METRICS_ADDRESS` (адрес `/metrics`, по умолчанию `:9091` у сервера и `:9092` у воркера), `GRAFANA_ADMIN_PASSWORD` (только в `.env`, генерирует `make env`).

Весь стенд занимает около 3 ГБ памяти Docker, больше всего — OpenSearch (heap 512 МБ, около 1.2 ГБ на контейнер) и Grafana. На Linux OpenSearch требует `sysctl -w vm.max_map_count=262144`; Docker Desktop это уже настроил. При первом старте Grafana скачивает с grafana.com плагин OpenSearch.

### Трейсы

Server и worker отправляют трейсы по OTLP/gRPC в Jaeger. Один trace покрывает загрузку целиком: HTTP-спан, спаны сервиса, запросы PostgreSQL (`postgres.*` и otelpgx), `s3.put_object`, публикацию из outbox (контекст трейса хранится в строке `outbox.trace_context`), получение сообщения воркером, его спаны S3 и БД. Удаление — так же, до удаления файлов воркером. Ретраи воркера — события в спане.

Сэмплер — `ParentBased(TraceIDRatioBased)`: новый трейс записывается с вероятностью `TRACE_SAMPLE_RATIO`, а продолжение чужого трейса (из `traceparent` или из сообщения outbox) следует решению родителя, поэтому трейс server → worker не рвётся. На стенде доля равна 1 (пишется всё), в бою её стоит снизить, например до `0.05`. Exemplars в метриках ставятся только для записанных трейсов.

Каждый ответ API содержит заголовок `X-Trace-ID`:

```sh
curl -si -H 'X-User-ID: gopher' -F file=@cat.png localhost:8080/api/v1/avatars | grep -i x-trace-id
# X-Trace-ID: 4bf92f3577b34da6a3ce929d0e0e4736  →  http://localhost:16686/trace/4bf92f3577b34da6a3ce929d0e0e4736
```

Jaeger 2.23 отдаёт список сервисов и поиск трейсов только через `/api/v3`, поэтому в Grafana включён флаг `jaegerEnableGrpcEndpoint`. Трейс по ID и переход из exemplar работают в Grafana, поиск трейсов по сервису — в UI Jaeger.

### Метрики

Server и worker отдают `/metrics` (Prometheus и OpenMetrics с exemplars `trace_id`):

| Метрика | Тип | Метки | Что считает |
|---|---|---|---|
| `http_requests_total` | counter | `method`, `route`, `code` | HTTP-запросы; `route` — шаблон chi, не сырой путь |
| `http_request_duration_seconds` | histogram | `method`, `route` | время ответа |
| `http_requests_in_flight` | gauge | | запросы в обработке |
| `avatars_uploads_total` | counter | `status`: `success`, `rejected`, `error` | загрузки; `rejected` — ошибка клиента (формат, размер, user id, оборванный запрос), `error` — сбой сервиса |
| `avatars_upload_duration_seconds` | histogram | `status` | время загрузки |
| `avatars_deletes_total` | counter | `status` | удаления |
| `avatars_storage_bytes` | gauge | `user_id` | объём оригиналов у 10 пользователей с наибольшим объёмом |
| `avatars_storage_total_bytes` | gauge | | объём всех оригиналов, по всем пользователям |
| `avatars_total` | gauge | `processing_status` | аватары по статусу обработки |
| `outbox_pending_events` | gauge | | события, ещё не отправленные в RabbitMQ |
| `avatars_processing_total` | counter | `operation`: `process`, `delete`; `status`: `success`, `error`, `skipped` | сообщения, обработанные воркером; `skipped` — повтор уже обработанного |
| `avatars_processing_duration_seconds` | histogram | `operation` | время обработки сообщения вместе с ретраями |
| `worker_retries_total` | counter | `operation` | повторные попытки |
| `worker_dead_lettered_total` | counter | `operation` | сообщения, отправленные в DLQ |
| `db_pool_connections` | gauge | `state`: `acquired`, `idle`, `total` | соединения пула pgx |
| `db_pool_max_connections`, `db_pool_acquires_total`, `db_pool_empty_acquires_total`, `db_pool_empty_acquire_wait_seconds_total` | | | размер пула, выдачи соединений и ожидание свободного |
| `circuit_breaker_state` | gauge | `name`: `s3`, `broker` | состояние circuit breaker: 0 closed, 1 half-open, 2 open; у worker — только `s3` |
| `circuit_breaker_transitions_total` | counter | `name`, `to` | переходы circuit breaker по состоянию, в которое он перешёл |

Плюс стандартные `go_*` и `process_*`. Статистику хранилища, число аватаров и outbox отдаёт только server — запросом в PostgreSQL при каждом scrape. Метка `user_id` есть только у топ-10 по объёму: число временных рядов не растёт вместе с числом пользователей, а объём конкретного пользователя виден по запросу из размеров в `GET /api/v1/users/{user_id}/avatars`. Счётчики по известным меткам начинаются с нуля, поэтому графики и алерты видят 0, а не пропуск. Prometheus также снимает RabbitMQ (`rabbitmq_detailed_queue_messages{queue}` и общие счётчики сообщений) и MinIO (`minio_s3_requests_total`, ёмкость дисков).

### Дашборды

В Grafana в папке GophProfile четыре дашборда (`deploy/helm/gophprofile/files/dashboards`, подключаются provisioning-ом; те же JSON чарт отдаёт Grafana в кластере):

- **Service overview** — состояние targets, RPS, доля 5xx, p95, загрузки в минуту, очереди и DLQ, outbox, число сработавших алертов, последние ошибки из OpenSearch;
- **RED** — rate, доля ошибок и p50/p95/p99 по `route` для HTTP и по операциям воркера, exemplars ведут в Jaeger;
- **Resources** — CPU, память, горутины и GC процессов, пул PostgreSQL, очереди и consumers RabbitMQ, диск и запросы MinIO;
- **Business KPIs** — загрузки и удаления по исходу, успешность и p95 загрузки, время обработки миниатюр, объём хранилища и топ-10 пользователей, ретраи и DLQ.

Пороги цветов на stat-панелях совпадают с порогами алертов. Нагрузку для графиков даёт `make load` (`scripts/load.sh`: загрузки, чтение, миниатюры, отклонённые файлы и удаления в темпе ниже лимита загрузок; `DURATION=300` — пять минут). Скриншоты сняты во время остановки MinIO:

| Overview | RED |
|---|---|
| ![Service overview](docs/img/grafana-overview.png) | ![RED](docs/img/grafana-red.png) |
| **Resources** | **Business KPIs** |
| ![Resources](docs/img/grafana-resources.png) | ![Business KPIs](docs/img/grafana-business.png) |

### Логи

Логи server и worker — JSON (slog) с полями `service`, `level`, `msg`, `trace_id`, `span_id`, `request_id`, `user_id`, `avatar_id`, `route`, `status`. Docker отдаёт их драйвером `fluentd` в Fluent Bit (`deploy/fluent-bit`), тот разбирает JSON и пишет в OpenSearch в индексы `gophprofile-logs-YYYY.MM.DD`; строки не в JSON (например, паника) сохраняются в поле `log`. `docker compose logs` продолжает работать.

Одноразовый контейнер `opensearch-init` (`deploy/opensearch/init.sh`) создаёт шаблон индекса, политику удаления индексов старше 7 дней, index pattern, сохранённые поиски, канал Notifications `gophprofile-alert-receiver` и монитор Alerting `gophprofile-error-logs`: раз в минуту он проверяет, были ли записи `level:ERROR` за последние 5 минут, и если были — отправляет webhook в `alert-receiver` (не чаще раза в 10 минут).

Примеры фильтров в Discover: `trace_id:<X-Trace-ID>`, `level:ERROR`, `user_id:gopher`, `service:gophprofile-worker and avatar_id:<id>`. Значение `trace_id` в Discover — ссылка на трейс в Jaeger. Последние ошибки видны и на overview-дашборде Grafana.

OpenSearch запускается без security-плагина и слушает только `127.0.0.1` — это стенд для разработки.

### Алерты

Правила — `deploy/helm/gophprofile/files/alerts.yml` (общие для compose и чарта), тесты на синтетических сериях — `deploy/prometheus/alerts_test.yml` (`make test-alerts`, promtool из образа Prometheus; то же в CI). Alertmanager (`deploy/alertmanager`) группирует по `alertname` и шлёт warning и critical разными маршрутами (`/alertmanager/warning`, `/alertmanager/critical`) в `alert-receiver` — эхо-сервер, который печатает каждый запрос: `docker compose logs -f alert-receiver`. На overview-дашборде — счётчик сработавших алертов и ссылка на Alertmanager.

Проверить вживую:

```sh
make load &                     # фоновая нагрузка, scripts/load.sh
docker compose stop minio       # загрузки отвечают 500, после открытия circuit breaker — сразу 503
# ~1 мин: HighErrorRate pending в http://localhost:9090/alerts, ещё 5 мин — firing,
# через group_wait 30 с JSON алерта в docker compose logs alert-receiver
docker compose start minio      # когда ошибки уйдут из 5-минутного окна — "status":"resolved"
docker compose stop worker      # через ~1.5 мин ServiceDown (critical)
docker compose start worker
```

Во время остановки MinIO воркер исчерпывает ретраи, сообщения уходят в `avatars.dlq` — сработают и `CircuitBreakerOpen`, и `DeadLetterQueueGrowing`, а монитор OpenSearch пришлёт webhook об ошибках в логах.

#### HighErrorRate

Больше 10% загрузок за 5 минут завершились ошибкой сервиса (не 4xx), 5 минут подряд. Смотреть `/health`, панель Recent errors и поиск «Ошибки» в OpenSearch Dashboards: чаще всего недоступен MinIO или PostgreSQL. По `trace_id` из лога — трейс в Jaeger, на каком шаге упало.

#### HighResponseTime

p95 загрузки больше 5 секунд 2 минуты подряд. Открыть exemplar на панели Upload duration (Business KPIs) — в трейсе видно, что медленное: `s3.put_object`, транзакция PostgreSQL или публикация. Проверить ресурсы MinIO и пул соединений на дашборде Resources.

#### HTTPHighErrorRate

Больше 5% HTTP-ответов — 5xx. На дашборде RED видно, какой `route`; дальше как для HighErrorRate.

#### ServiceDown

Prometheus минуту не может снять метрики server или worker, либо у Deployment нет доступных реплик. В K8s проверьте `kubectl -n gophprofile get deploy,pods` и логи проблемного пода. В Compose — `docker compose ps` и `docker compose logs server worker`: процессы завершаются при потере RabbitMQ и перезапускаются Compose.

#### DeadLetterQueueGrowing

Воркер исчерпал ретраи и отправил сообщения в `avatars.dlq`. Причина — в логах `level:ERROR` с `msg:"message failed"`; после устранения сообщения можно вернуть через management UI RabbitMQ (Shovel или Get/Publish) либо удалить.

#### ProcessingBacklog

В `avatars.processing` больше 50 сообщений 5 минут: воркер не успевает или не работает. Проверить consumers на дашборде Resources и время обработки на RED.

#### OutboxBacklog

Больше 100 событий в outbox 5 минут: relay в server не публикует. Проверить доступность RabbitMQ и логи server.

#### CircuitBreakerOpen

Circuit breaker зависимости `name` (`s3` или `broker`) в server или worker больше минуты открыт или пробует вызовы и снова открывается: API отвечает 503, события ждут в outbox. Breaker, оставшийся half-open без трафика, алерт не поднимает. Проверить `/health` и сам MinIO или RabbitMQ; переходы видны в логах (`msg:"circuit breaker state changed"`). После восстановления зависимости breaker закрывается сам, перезапуск не нужен.

## Запуск для разработки

```sh
make env
make up-deps       # PostgreSQL, RabbitMQ, MinIO
make run-server    # миграции применяются при старте
make run-worker
```

Миграции можно применить и отдельно: `make migrate` (или `/app/migrate` в образе). Команда ждёт, пока PostgreSQL начнёт принимать подключения (до `MIGRATE_WAIT`), повторный запуск ничего не меняет. С `MIGRATE_ON_START=false` server и worker миграции не трогают, а только сверяют версию схемы и не стартуют, если она старше встроенных миграций или осталась «dirty» после сбоя.

## Настройки

Каждый параметр задаётся флагом или переменной окружения; флаг приоритетнее.

| Переменная | Флаг | По умолчанию | Кто читает |
|---|---|---|---|
| `DATABASE_DSN` | `-d` | обязательна | server, worker, migrate |
| `AMQP_URL` | `-amqp` | обязательна | server, worker |
| `S3_ENDPOINT` | `-s3-endpoint` | обязательна (`host:port`) | server, worker |
| `S3_ACCESS_KEY` | `-s3-access-key` | обязательна | server, worker |
| `S3_SECRET_KEY` | `-s3-secret-key` | обязательна | server, worker |
| `S3_BUCKET` | `-s3-bucket` | `avatars` | server, worker |
| `S3_USE_SSL` | `-s3-use-ssl` | `false` | server, worker |
| `LOG_LEVEL` | `-log-level` | `info` | server, worker, migrate |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | `-otlp-endpoint` | пусто — трейсы не отправляются | server, worker |
| `TRACE_SAMPLE_RATIO` | `-trace-sample-ratio` | `1` — доля записываемых новых трейсов, от 0 до 1 | server, worker |
| `METRICS_ADDRESS` | `-metrics-address` | `:9091` у server, `:9092` у worker — адрес `/metrics` | server, worker |
| `MIGRATE_ON_START` | `-migrate-on-start` | `true`; `false` — только проверка версии схемы | server, worker |
| `MIGRATE_WAIT` | `-wait` | `60s` — сколько ждать доступности БД | migrate |
| `ADDRESS` | `-a` | `:8080` | server |
| `MAX_UPLOAD_SIZE` | `-max-upload-size` | `10485760` (10 МБ) | server |
| `WEB_DIR` | `-web-dir` | `./web` | server |
| `CORS_ALLOWED_ORIGINS` | `-cors-allowed-origins` | пусто | server |
| `RATE_LIMIT_RPS` | `-rate-limit-rps` | `100` | server |
| `UPLOAD_RATE_LIMIT` | `-upload-rate-limit` | `10` | server |
| `TRUSTED_PROXIES` | `-trusted-proxies` | пусто — `X-Forwarded-For` не учитывается; CIDR прокси через запятую | server |
| `SHUTDOWN_DELAY` | `-shutdown-delay` | `5s` — после SIGTERM `/readyz` отдаёт 503, сервер ещё принимает запросы | server |
| `SHUTDOWN_TIMEOUT` | `-shutdown-timeout` | `15s` — на завершение запросов в работе | server |
| `WORKER_PREFETCH` | `-prefetch` | `10` | worker |
| `WORKER_MAX_RETRIES` | `-max-retries` | `5` | worker |

## API

Ошибки возвращаются как `{"error": "...", "details": "..."}`. Поддерживаемые форматы — JPEG, PNG, WebP; размеры — `original`, `100x100`, `300x300`.

Загрузка (multipart, поле `file`, до 10 МБ):

```sh
curl -i -F file=@cat.png -H 'X-User-ID: gopher@example.com' http://localhost:8080/api/v1/avatars
# 201 {"id":"…","user_id":"gopher@example.com","url":"/api/v1/avatars/…","status":"processing","created_at":"…"}
# 400 {"error":"Invalid file format","details":"Supported formats: jpeg, png, webp"}
# 413 {"error":"File too large","max_size":10485760}
```

Картинка по id, с выбором размера и формата (по умолчанию — оригинал в исходном формате; ответы с `ETag` и `Cache-Control: public, max-age=86400`, поддерживаются `If-None-Match` → 304 без чтения файла и `HEAD`):

```sh
curl -o avatar.png http://localhost:8080/api/v1/avatars/{id}
curl -o thumb.webp 'http://localhost:8080/api/v1/avatars/{id}?size=100x100&format=webp'
```

Текущий (последний загруженный) аватар пользователя; если его нет — PNG-заглушка. Он меняется после каждой загрузки и удаления, поэтому отдаётся с `Cache-Control: no-cache`: браузер каждый раз сверяет `ETag` и получает 304, пока аватар тот же:

```sh
curl -o me.jpg 'http://localhost:8080/api/v1/users/gopher@example.com/avatar?size=300x300'
```

Метаданные и список аватаров пользователя (новые первыми):

```sh
curl http://localhost:8080/api/v1/avatars/{id}/metadata
# {"id":"…","user_id":"…","file_name":"cat.png","mime_type":"image/png","size":1024,
#  "dimensions":{"width":640,"height":480},
#  "thumbnails":[{"size":"100x100","url":"/api/v1/avatars/…?size=100x100"}, …],
#  "status":"ready","url":"/api/v1/avatars/…","created_at":"…","updated_at":"…"}
curl http://localhost:8080/api/v1/users/gopher@example.com/avatars
```

`status`: `processing` — миниатюры ещё строятся, `ready` — готовы, `failed` — не удалось загрузить или обработать.

Удаление — только своих аватаров (`X-User-ID` должен совпадать с владельцем):

```sh
curl -i -X DELETE -H 'X-User-ID: gopher@example.com' http://localhost:8080/api/v1/avatars/{id}
curl -i -X DELETE -H 'X-User-ID: gopher@example.com' http://localhost:8080/api/v1/users/gopher@example.com/avatar
# 204; чужой — 403 {"error":"Forbidden","details":"You can only delete your own avatars"}; нет такого — 404
```

Состояние зависимостей (200 или 503 `degraded`; подробности ошибки — в логе сервера):

```sh
curl http://localhost:8080/health
# {"status":"ok","components":{"broker":"ok","database":"ok","storage":"ok"}}
```

Вызовы MinIO (server и worker) и публикация событий в RabbitMQ идут через circuit breaker ([sony/gobreaker](https://github.com/sony/gobreaker)). Он открывается, если за 10 секунд было не меньше 5 вызовов и половина из них — сбои, или после 5 сбоев подряд, сколько бы они ни длились (клиент MinIO сам повторяет запрос несколько секунд, и в 10-секундное окно их помещается меньше пяти); «нет такого объекта» и отменённые клиентом запросы сбоем не считаются. Пока breaker открыт, запросы к картинкам, загрузка и удаление сразу получают 503 `{"error":"Service temporarily unavailable"}` с `Retry-After: 15`, а не ждут таймаутов и ретраев клиента MinIO; в метриках загрузка считается как `status="error"`. Через 15 секунд breaker пропускает до 3 пробных вызовов: успешные закрывают его, сбой открывает снова. Relay при открытом breaker не трогает брокер, события остаются в outbox до следующей попытки. Проверка зависимостей в `/health` идёт мимо breaker, чтобы показывать состояние самого MinIO и не держать breaker открытым. Смена состояния пишется в лог (открытие — `WARN`) и в метрики `circuit_breaker_*`. PostgreSQL не оборачивается: без БД сервис бесполезен, у пула pgx свои таймауты.

## Веб-интерфейс

`http://localhost:8080/` открывает форму загрузки, галерея пользователя — `/web/gallery/{user_id}`: миниатюры, статус обработки (обновляется раз в 2 секунды) и удаление. Страница основана на шаблоне курса [go-avatar-service-template](https://github.com/Yandex-Practicum/go-avatar-service-template) (MIT), стили Tailwind подключаются с CDN. Без JavaScript форма отправляется на `POST /web/upload` и после загрузки перенаправляет в галерею.

## Безопасность

- Формат определяется по magic bytes (JPEG, PNG, WebP), расширение и `Content-Type` клиента не учитываются. Перед декодированием проверяются размеры — больше 8000×8000 отклоняется (защита от decompression bomb), затем файл декодируется целиком: обрезанные файлы и данные после конца PNG или WebP (полиглоты) дают 400.
- Тело запроса ограничено через `MaxBytesReader` на обоих путях загрузки (`POST /api/v1/avatars` и `POST /web/upload`): `MAX_UPLOAD_SIZE` плюс 1 МБ на служебные части multipart, превышение — 413.
- Rate limiting по IP клиента: общий лимит на `/api/*` — `RATE_LIMIT_RPS` запросов в секунду, отдельный на загрузку через API и веб вместе — `UPLOAD_RATE_LIMIT` в минуту. Ответ 429 `{"error":"Too many requests"}` с `Retry-After`. Значение `0` отключает лимит.
- IP клиента — `RemoteAddr`. За обратным прокси (ingress-nginx) в `TRUSTED_PROXIES` перечисляются его сети: если запрос пришёл с доверенного адреса, клиентом считается самый правый адрес `X-Forwarded-For` вне доверенных сетей, иначе — `RemoteAddr`, так что подделанный заголовок от клиента напрямую не работает. Тот же IP пишется в access-лог (`client_ip`). ingress-nginx с настройками по умолчанию перезаписывает `X-Forwarded-For` адресом, который видит сам; `use-forwarded-headers` включать нельзя — тогда клиент сможет подставить любой адрес. Если в заголовке нет адреса вне доверенных сетей, клиентом считается сам прокси.
- Лимиты считаются в памяти каждой реплики сервера: при N репликах суммарный лимит для клиента — лимит × N, и он плавает вместе с HPA. Это осознанный компромисс: общий счётчик требует Redis, а грубую защиту на входе даёт `limit-rps` ingress-nginx.
- CORS: `CORS_ALLOWED_ORIGINS` — список origin через запятую (`*` — любой), им разрешены `GET, POST, DELETE` с заголовками `Content-Type, X-User-ID`. Картинки (`GET /api/v1/avatars/{id}`, `GET /api/v1/users/{user_id}/avatar`) доступны с любого origin, чтобы их можно было встраивать на сторонние сайты.
- `X-User-ID` и `{user_id}` в пути: непустая строка до 255 символов из `A-Z a-z 0-9 . _ % + @ -`, иначе 400 `{"error":"Invalid user id"}`.
- Все ответы идут с `X-Content-Type-Options: nosniff`, картинки — с `Content-Disposition: inline`. Имя файла из формы очищается от путей и управляющих символов и обрезается до 255 символов перед записью в БД. Внутренние ошибки возвращаются клиенту как `{"error":"Internal server error"}` без подробностей.

## Тесты и линтер

```sh
make test               # unit-тесты с -race
make cover              # покрытие unit-тестами (без cmd/)
make test-integration   # unit + интеграционные; нужен Docker, PostgreSQL, MinIO и RabbitMQ поднимаются через testcontainers
make lint               # golangci-lint v2
make test-alerts        # конфиги Prometheus и Alertmanager, promtool test rules; нужен Docker
make helm-check         # helm lint и kubeconform для чартов с values по умолчанию, dev и prod; нужен Docker
make helm-scan          # trivy config по отрендеренным манифестам; нужен Docker
```

Интеграционные тесты помечены build-тегом `integration`. Тесты трейсинга работают на in-memory exporter (`internal/telemetry/telemetrytest`), метрик — на отдельном registry. В CI (`.github/workflows/test.yml`) отдельными job идут линтер, unit-тесты с покрытием, интеграционные тесты, `make test-alerts`, проверка `docker compose config` и проверка чартов (`make helm-check`, `make helm-scan`).
