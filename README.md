# GophProfile

Сервис аватарок: загрузка, хранение и выдача изображений через REST API и веб-интерфейс. Оригинал доступен сразу, миниатюры 100×100 и 300×300 строит воркер. Удаление файлов тоже выполняется асинхронно.

## Архитектура

```mermaid
flowchart TB
    Client[HTTP-клиент] --> Server[Server: API и веб]
    Server -->|Оригиналы| S3[(MinIO)]
    Server -->|Метаданные и событие| DB[(PostgreSQL / outbox)]
    DB -->|События| Relay[Relay внутри server]
    Relay --> MQ[RabbitMQ: processing и deletion]
    MQ --> Worker[Worker]
    Worker -->|Миниатюры и удаление| S3
    Worker -->|Статус и message_id| DB
    Worker -->|Ретраи исчерпаны| DLQ[RabbitMQ: avatars.dlq]
```

Сценарии в `internal/service` работают через порты (`ports.go`), адаптеры PostgreSQL, S3 и RabbitMQ реализуют эти порты. Relay забирает события через `FOR UPDATE SKIP LOCKED` и удаляет их из outbox после подтверждения RabbitMQ. При сбое события остаются в БД. Доставка — «хотя бы один раз»: воркер отбрасывает уже обработанные `message_id`. До готовности миниатюр сервер может изменить размер оригинала на лету.

```mermaid
flowchart TB
    Client[HTTP-клиент] --> Controller
    subgraph Edge[namespace: ingress-nginx]
        Controller[Ingress controller]
        IngressSM[ServiceMonitor ingress-nginx] -.-> Controller
    end
    subgraph App[namespace: gophprofile — трафик подов ограничен NetworkPolicy]
        Ingress[Ingress] --> ServerSvc[Service server]
        ServerSvc --> Server[Deployment server]
        WorkerSvc[Service worker: метрики] --> Worker[Deployment worker]
        HpaServer[HPA server] --> Server
        HpaWorker[HPA worker] --> Worker
        Pdb[PDB server и worker] -.-> Server
        Pdb -.-> Worker
        Migrate[Job migrate: pre-install и pre-upgrade]
        AppSM[ServiceMonitor server и worker] -.-> ServerSvc
        AppSM -.-> WorkerSvc
    end
    subgraph Deps[namespace: gophprofile-deps — трафик подов ограничен NetworkPolicy]
        PG[Service и StatefulSet PostgreSQL] --- PGData[(PVC)]
        MQ[Service и StatefulSet RabbitMQ] --- MQData[(PVC)]
        S3[Service и StatefulSet MinIO] --- S3Data[(PVC)]
        DepsSM[ServiceMonitor RabbitMQ и MinIO] -.-> MQ
        DepsSM -.-> S3
    end
    subgraph Monitoring[namespace: monitoring]
        Prom[Prometheus] --> AM[Alertmanager]
        Grafana -->|PromQL| Prom
    end
    Controller --> Ingress
    Server --> PG & MQ & S3
    Worker --> PG & MQ & S3
    Migrate --> PG
    Prom -.->|Обнаружение целей| IngressSM & AppSM & DepsSM
```

## Быстрый старт: Docker Compose

Нужны Docker с Compose v2, `make` и `openssl`. Из корня репозитория:

```sh
test -f .env || make env
make up
curl -fsS --retry 30 --retry-connrefused --retry-delay 2 --retry-max-time 90 --max-time 5 http://localhost:8080/health
```

Docker проверяет, что HTTP-сервер отвечает на `/livez`, без обращения к зависимостям. Команда выше проверяет `/health`: он также проверяет PostgreSQL, RabbitMQ и MinIO.

Веб-интерфейс — [localhost:8080](http://localhost:8080/), галерея — `/web/gallery/{user_id}`. `make logs` показывает логи server и worker, `make down` останавливает стенд без удаления томов. Вместе с приложением запускается [стек наблюдаемости](#docker-compose). На Linux для OpenSearch задайте `sudo sysctl -w vm.max_map_count=262144`. Если сборка падает на `go mod download` с сетевой ошибкой, проверьте доступ к `proxy.golang.org` из Docker и настройки прокси Docker Desktop.

`make env` создаёт `.env` из `.env.example` со случайными паролями и не перезаписывает существующий файл. Если файл от старой версии, дополните его по `.env.example`, в частности `GRAFANA_ADMIN_PASSWORD`. Пароли зависимостей должны быть URL-safe: они используются в строках подключения. Не меняйте пароли PostgreSQL или RabbitMQ в `.env` без смены учётных данных в самих сервисах: существующие тома уже инициализированы.

## Деплой в Kubernetes

### Локальный кластер

Проверено на Docker Desktop 4.90: **Settings → Kubernetes → Enable Kubernetes → kind**, Kubernetes 1.36.1, один узел `desktop-control-plane`. Выделите не меньше 4 CPU и 8 ГБ памяти. Нужны `kubectl` (проверен 1.36.1) и Helm 3 или 4 (проверен 4.3.2). У локального кластера StorageClass `standard`, CNI kindnet с поддержкой NetworkPolicy и pod CIDR `10.244.0.0/16`. Остановите другой сервис, если он занимает порты 80/443.

```sh
kubectl config use-context docker-desktop
kubectl get nodes
kubectl get storageclass
test -f .env || make env
make k8s-up
make k8s-status
kubectl -n gophprofile get pods,hpa,ingress
curl -fsS http://gophprofile.localhost/health
```

Должны быть готовы две реплики server и одна worker, PVC зависимостей — `Bound`. HPA может сначала показать `<unknown>`, пока metrics-server не соберёт данные. `/health` должен вернуть `status: ok` и три доступные зависимости. Docker Desktop публикует LoadBalancer на localhost; `gophprofile.localhost` работает без записи в `/etc/hosts`. Проверить загрузку можно через [Swagger UI](http://gophprofile.localhost/swagger/) или командами из раздела [API](#api).

Вместо `make k8s-up` можно вручную запустить те же шаги по очереди:

| Команда | Что делает |
|---|---|
| `make k8s-monitoring` | Ставит kube-prometheus-stack 94.2.0 в `monitoring` и создаёт `grafana-admin` из `.env`. Идёт первым: дальше нужны CRD `ServiceMonitor` и `PrometheusRule`. |
| `make k8s-ingress` | Ставит ingress-nginx 4.15.1 в `ingress-nginx`: LoadBalancer на 80/443, метрики включены. До появления Ingress nginx отвечает 404. Контроллер снят с поддержки; здесь он нужен для ТЗ, для боевого кластера выберите поддерживаемый контроллер и адаптируйте Ingress и NetworkPolicy. |
| `make k8s-metrics` | Ставит metrics-server 3.14.0 в `kube-system` для HPA и `kubectl top`. |
| `make k8s-image` | Собирает локальный `gophprofile:<версия>` и импортирует его в containerd узла kind. |
| `make k8s-deps` | Применяет namespace из `deploy/k8s/namespace.yaml` (`make k8s-namespace`) и ставит PostgreSQL, RabbitMQ и MinIO чартом `deploy/helm/gophprofile-deps`, с ServiceMonitor для RabbitMQ и MinIO. |
| `make k8s-deploy` | Применяет те же namespace и ставит `deploy/helm/gophprofile` с `values-dev.yaml` и тегом из `make k8s-image`. Job миграций стартует перед приложением. |

Цели, обращающиеся к кластеру, проверяют текущий контекст; другой контекст нужно выбрать явно и передать через `KUBE_CONTEXT`. Для импорта в другой узел задайте `KIND_NODE` или доставьте образ в кластер отдельно.

### Values, обновление и откат

- **Dev**: `values-dev.yaml` задаёт адреса сервисов в `gophprofile-deps`, `TRUSTED_PROXIES` для kind и Ingress `gophprofile.localhost`. `secret.fromDeps.enabled` читает `gophprofile-deps` Secret через Helm `lookup`, чтобы собрать переменные для приложения. Secret зависимостей генерируется при первом запуске; при обновлении переиспользуется. Оставляйте его вместе с PVC.
- **Prod**: `values-prod.yaml` — пример для внешних PostgreSQL, RabbitMQ и S3. Подставьте адреса, разрешённые CIDR и порты зависимостей (включая S3 endpoint или egress-прокси), доверенные сети контроллера, настройки OTLP, DNS, TLS и issuer cert-manager. До установки создайте в namespace приложения `secret.existingSecret` (по умолчанию `gophprofile-credentials`) с ключами `DATABASE_DSN`, `AMQP_URL`, `S3_ACCESS_KEY`, `S3_SECRET_KEY`, например через Sealed Secrets или External Secrets. При пустом `image.tag` чарт берёт `appVersion`: workflow публикует тег образа `1.0.0` при пуше Git-тега `v1.0.0`. Убедитесь, что образ доступен узлам; можно явно задать уже опубликованный `image.tag`. Когда namespace, Secret, Ingress-контроллер, metrics-server и CRD мониторинга готовы, установите приложение с вашими настройками поверх prod values:

```sh
helm upgrade --install gophprofile deploy/helm/gophprofile -n gophprofile \
  -f deploy/helm/gophprofile/values-prod.yaml -f prod-overrides.yaml --wait --timeout 10m
```

Рендер dev-манифестов без кластера и без реальных секретов:

```sh
helm template gophprofile deploy/helm/gophprofile -n gophprofile \
  -f deploy/helm/gophprofile/values-dev.yaml \
  --set secret.existingSecret=preview-only
helm template gophprofile-deps deploy/helm/gophprofile-deps -n gophprofile-deps \
  --set metrics.serviceMonitor.enabled=true
```

`preview-only` заменяет `lookup` ссылкой на заглушку, поэтому отдельный Secret-хук в таком рендере отсутствует. `make helm-check` проверяет и вариант со сгенерированным чартом Secret. Не публикуйте вывод рендера с рабочими учётными данными.

Для обновления dev из исходников соберите и импортируйте образ с новым тегом, а затем передайте тот же тег в `helm upgrade`. Используйте новый тег для каждой сборки: при повторном теге и `IfNotPresent` поды могут продолжить работать со старым образом.

```sh
VERSION="dev-$(date -u +%Y%m%d%H%M%S)"
make k8s-image VERSION="$VERSION"
helm upgrade gophprofile deploy/helm/gophprofile -n gophprofile \
  -f deploy/helm/gophprofile/values-dev.yaml --set "image.tag=$VERSION" --wait --timeout 10m
helm history gophprofile -n gophprofile
```

Для отката задайте `REVISION` по выводу `helm history` и выполните `helm rollback gophprofile "$REVISION" -n gophprofile --wait --timeout 10m`. Откат Helm возвращает манифесты, **не схему БД**; сначала убедитесь, что версия схемы совместима с выбранной ревизией.

Мигратор ждёт подключения до 60 с (`MIGRATE_WAIT`), затем ограничивает весь этап изменения схемы 180 с. Чтение версии ограничено 5 с. На выделенной сессии PostgreSQL действуют `lock_timeout=5s` и `statement_timeout=20s`, в том числе для `-force`. Эти ограничения не меняют бюджеты обычных запросов server и worker. По SIGTERM команда отменяет SQL и завершается с ошибкой; если отметка `dirty` уже записана, автоматического `-force` нет. У Helm Job внешний дедлайн 300 с и grace period pod 30 с.

**Если упала миграция:** `kubectl -n gophprofile logs job/gophprofile-migrate --all-containers=true` и `helm status gophprofile -n gophprofile` покажут ошибку Job и состояние `failed`. На upgrade старые поды могут продолжать работать, но новые с `MIGRATE_ON_START=false` не стартуют при `dirty`. Сделайте резервную копию и проверьте фактическую схему: если неудачная транзакция откатилась (либо вы восстановили схему), снимите `dirty`, указав её действительную версию `SCHEMA_VERSION`:

```sh
kubectl -n gophprofile exec deploy/gophprofile-server -- /app/migrate -force "$SCHEMA_VERSION"
kubectl -n gophprofile delete job gophprofile-migrate
```

`-force` меняет только отметку версии, не выполняет DDL. Если живого пода нет, в dev можно пробросить PostgreSQL командой `kubectl -n gophprofile-deps port-forward svc/gophprofile-deps-postgres 15432:5432` и запустить `DATABASE_DSN="$ADMIN_DSN" go run ./cmd/migrate -force "$SCHEMA_VERSION"`: `ADMIN_DSN` должен указывать на ту же БД через `127.0.0.1:15432`. В prod используйте административное окружение с доступом к БД. После исправления миграции повторите `helm upgrade` с исправленным образом; для возврата к предыдущему релизу восстановите совместимую схему и сделайте `helm rollback`.

### Остановка и диагностика

`make k8s-down` удаляет релизы приложения и зависимостей, но оставляет namespace, PVC зависимостей, их Secret, monitoring, ingress-nginx и metrics-server. Отсутствующий релиз пропускается, а ошибка доступа или таймаут прерывают команду. Если стенд нужен с нуля, сначала сохраните данные и согласуйте удаление namespace/PVC: это уничтожит локальную БД, файлы и очереди. Если инфраструктура больше никому не нужна, её можно снять отдельно: `helm uninstall ingress-nginx -n ingress-nginx`, `helm uninstall monitoring -n monitoring`, `helm uninstall metrics-server -n kube-system`. CRD мониторинга оставьте, если ими пользуются другие релизы.

| Симптом | Проверка |
|---|---|
| `ImagePullBackOff` | `kubectl -n gophprofile describe pod <pod>` или `describe pod` для Job: проверьте имя и тег. Локальный образ из хранилища Docker сам по себе не виден kind: `docker exec desktop-control-plane ctr -n k8s.io images ls`. Повторите `make k8s-image` с тем же тегом; для GHCR проверьте публикацию и доступ. |
| PVC в `Pending` | `kubectl -n gophprofile-deps describe pvc <pvc>` и `kubectl get storageclass`: проверьте события provisioner и наличие `standard` (или настройте StorageClass в values зависимостей). При `WaitForFirstConsumer` проверьте и события пода StatefulSet. |
| Под работает, но запросы к зависимости зависают | Сверьте `kubectl get networkpolicy -A`, метки namespace и подов, DNS и порты с `networkPolicy.egress.*.to` и политиками зависимостей. Тестируйте из сетевого namespace проблемного пода через `kubectl -n gophprofile debug <pod> --profile=restricted --image=busybox:1.36 -it -- sh`, затем `nslookup` и `nc -w 4 -z` на нужный адрес и порт. `port-forward` не проверяет этот сетевой путь. |
| 404 от nginx / HPA без метрик | Проверьте host Ingress и endpoints Service (`kubectl -n gophprofile get endpointslices`); для HPA — `kubectl top pods -n gophprofile` и `kubectl -n kube-system logs deploy/metrics-server`. |

#### Проверка NetworkPolicy

```sh
kubectl -n default run verify-gophprofile-netpol --restart=Never --image=busybox:1.36 -i --rm --command -- sh -c '
  for target in gophprofile-server.gophprofile.svc.cluster.local:80 gophprofile-deps-postgres.gophprofile-deps.svc.cluster.local:5432; do
    nslookup "${target%:*}" >/dev/null || exit 1
    time nc -w 4 -z "${target%:*}" "${target##*:}"
    echo "$target exit=$?"
  done'
kubectl -n gophprofile exec deploy/gophprofile-server -- nc -w 4 -z gophprofile-deps-postgres.gophprofile-deps.svc.cluster.local 5432
kubectl -n gophprofile exec deploy/gophprofile-worker -- nc -w 4 -z 1.1.1.1 443
kubectl -n gophprofile auth can-i get secrets --as=system:serviceaccount:gophprofile:gophprofile-server
curl -fsS http://gophprofile.localhost/health
```

Из `default` DNS отвечает, но оба подключения истекают через 4 секунды. Server подключается к PostgreSQL, worker не может выйти в интернет. Проверка ServiceAccount возвращает `no`, а через Ingress `/health` возвращает `status: ok`. Метрики при этом доступны Prometheus (проверьте Targets).

## API

[OpenAPI 3.1](api/openapi.yaml) раздаётся на `/openapi.yaml`. Интерактивная документация — [Swagger UI в Kubernetes](http://gophprofile.localhost/swagger/) и [в Compose](http://localhost:8080/swagger/). Браузеру нужен доступ к `cdn.jsdelivr.net`.

```sh
BASE_URL=http://localhost:8080  # в K8s: http://gophprofile.localhost
curl -fsS -F file=@internal/handlers/assets/placeholder.png -H 'X-User-ID: readme-demo' "$BASE_URL/api/v1/avatars"
curl -fsS -o thumb.webp "$BASE_URL/api/v1/users/readme-demo/avatar?size=100x100&format=webp"
```

## Наблюдаемость

### Docker Compose

| Сервис | Адрес | Что смотреть |
|---|---|---|
| Grafana | [localhost:3000](http://localhost:3000) | `admin` / `GRAFANA_ADMIN_PASSWORD` из `.env`, папка **GophProfile**. |
| Prometheus | [Targets](http://localhost:9090/targets), [Alerts](http://localhost:9090/alerts) | Scrape server, worker, RabbitMQ, MinIO и Alertmanager; правила приложения. |
| Alertmanager | [localhost:9093](http://localhost:9093) | Активные алерты. Warning и critical отправляются разными webhook-маршрутами в `alert-receiver`; смотрите `docker compose logs -f alert-receiver`. |
| Jaeger | [localhost:16686](http://localhost:16686) | HTTP → PostgreSQL/S3 → outbox → RabbitMQ → worker. Ищите трейс по `X-Trace-ID` из ответа или переходите из exemplar в Grafana. |
| OpenSearch Dashboards | [localhost:5601](http://localhost:5601) | Fluent Bit собирает JSON-логи server и worker. В Discover есть сохранённые поиски «Ошибки» и «По trace_id». Монитор отправляет webhook, если обнаружит `level:ERROR` за последние 5 минут (проверка раз в минуту, уведомления не чаще раза в 10 минут). |

Compose — стенд для разработки, OpenSearch и его UI работают без security-плагина. `make load` создаёт трафик для дашбордов, `DURATION=300 make load` — примерно пять минут.

### Kubernetes

Prometheus Operator обнаруживает ServiceMonitor и PrometheusRule во всех namespace. В dev и prod включены `metrics.serviceMonitor.enabled`, `metrics.prometheusRule.enabled` и `metrics.dashboards.enabled`. В Targets проверьте `UP` у всех реплик server и worker, MinIO, RabbitMQ (включая `/metrics/detailed` для очередей) и ingress-nginx.

Освободите локальные порты от Compose или выберите другие; команды запускаются в отдельных терминалах:

```sh
kubectl -n monitoring port-forward svc/monitoring-grafana 3000:80
kubectl -n monitoring port-forward svc/monitoring-kube-prometheus-prometheus 9090:9090
kubectl -n monitoring port-forward svc/monitoring-kube-prometheus-alertmanager 9093:9093
```

Адреса и логин — как для Compose. В Kubernetes Alertmanager принимает алерты, но в dev использует пустой приёмник; Jaeger и OpenSearch базовый стенд не поднимает. В Grafana рядом с **GophProfile** доступны дашборды кластера: **Kubernetes / Compute Resources / Namespace (Pods)** (выберите `gophprofile`) и **Node Exporter / Nodes**.

```sh
WORKERS=8 make k8s-load                  # трафик и тестовые аватары на локальном стенде
kubectl -n gophprofile get hpa -w       # в другом терминале
kubectl -n gophprofile top pods
```

По умолчанию нагрузка идёт 5 минут; длительность задаёт `DURATION` (секунды), адрес — `BASE_URL`. Скрипту нужен curl 7.75 или новее. В итоговой сводке первая колонка — число ответов, вторая — HTTP-код, третья — код завершения curl.

При росте CPU или памяти относительно requests HPA добавляет реплики server, после спада ждёт 5 минут перед уменьшением. Возможны 429, пока новых реплик ещё нет. Панели **Requests by pod** и **Replicas and HPA** показывают перераспределение трафика.

![Цели Prometheus в Kubernetes](docs/img/k8s-targets.png)

| Трафик и HPA в Service overview | Ресурсы подов в Kubernetes |
|---|---|
| ![Запросы по подам и реплики под нагрузкой](docs/img/k8s-traffic-hpa.png) | ![Ресурсы подов namespace gophprofile](docs/img/k8s-namespace-pods.png) |

### Метрики и дашборды

В K8s server отдаёт `/metrics` на 9091, worker — на 9092. В Compose оба слушают 9091 в своих контейнерах. Ниже метки источников метрик без меток scrape-цели (`job`, `instance`, в K8s также `namespace`, `pod`). Гистограммы могут содержать exemplars с `trace_id`.

| Метрика | Тип | Метки | Что считает |
|---|---|---|---|
| `http_requests_total` | counter | `method`, `route`, `code` | Запросы; `route` — шаблон chi, не сырой путь. |
| `http_request_duration_seconds` | histogram | `method`, `route` | Время ответа. |
| `http_requests_in_flight` | gauge | — | Запросы в обработке. |
| `avatars_uploads_total`, `avatars_upload_duration_seconds` | counter, histogram | `status` | Загрузки и длительность: `success`, `rejected` (клиент), `error` (сервис). |
| `avatars_deletes_total` | counter | `status` | Удаления по исходу. |
| `avatars_storage_bytes`, `avatars_storage_total_bytes` | gauge | `user_id` у первой | Объём оригиналов по топ-10 пользователей и суммарный объём. |
| `avatars_total` | gauge | `processing_status` | Аватары по статусу обработки. |
| `outbox_pending_events` | gauge | — | События, ещё не отправленные в RabbitMQ. |
| `avatars_processing_total` | counter | `operation`, `status` | Исход обработки: `success`, `error`, `skipped` (повтор). |
| `avatars_processing_duration_seconds` | histogram | `operation` | Время обработки сообщения вместе с ретраями. |
| `worker_retries_total`, `worker_dead_lettered_total` | counter | `operation` | Повторные попытки и отправка в DLQ. |
| `db_pool_connections`, `db_pool_max_connections` | gauge | `state` у первой | Соединения pgx по состояниям и максимальный размер пула. |
| `db_pool_acquires_total`, `db_pool_empty_acquires_total`, `db_pool_empty_acquire_wait_seconds_total` | counter | — | Выдачи соединений, ожидания свободного соединения и суммарное время ожидания. |
| `circuit_breaker_state` | gauge | `name` | `0` closed, `1` half-open, `2` open; `s3` и `broker` (у worker только `s3`). |
| `circuit_breaker_transitions_total` | counter | `name`, `to` | Переходы breaker по целевому состоянию. |
| `rabbitmq_detailed_queue_messages` | gauge | `queue`, `vhost` | Сообщения в очередях, включая `avatars.processing` и `avatars.dlq`. |
| `minio_s3_requests_total` | counter | `api`, `server` | Запросы к S3 по операциям. |
| `minio_cluster_capacity_usable_total_bytes`, `minio_cluster_capacity_usable_free_bytes` | gauge | `server` | Общая и свободная полезная ёмкость MinIO. |

В обоих окружениях используются JSON из `deploy/helm/gophprofile/files/dashboards`. [Service overview](docs/img/grafana-overview.png) — доступность, RPS, ошибки, очереди, outbox и алерты; [RED](docs/img/grafana-red.png) — rate, ошибки и перцентили длительности по маршруту и операции; [Resources](docs/img/grafana-resources.png) — CPU, память, GC, пул БД, RabbitMQ и MinIO; [Business KPIs](docs/img/grafana-business.png) — загрузки, удаления, миниатюры и объём хранилища. Панели Jaeger и OpenSearch требуют соответствующих источников данных.

### Алерты

Общие правила для Compose и K8s — [`alerts.yml`](deploy/helm/gophprofile/files/alerts.yml). `make test-alerts` проверяет конфиги и правила на синтетических рядах. Заголовки ниже — якоря `runbook_url` из алертов.

#### HighErrorRate

Warning: ошибки сервиса (`status="error"`) — больше 10% загрузок за окно 5 минут, 5 минут подряд. Проверьте `/health`, ошибки в логах и `trace_id`, чтобы отличить сбой MinIO от БД.

#### HighResponseTime

Critical: p95 загрузки за окно 5 минут больше 5 секунд в течение 2 минут. Откройте Upload duration и exemplar (если доступен Jaeger); проверьте задержки S3 и пул БД на Resources.

#### HTTPHighErrorRate

Warning: 5xx без `/health` — больше 5% HTTP-ответов за окно 5 минут, 5 минут подряд. Найдите проблемный `route` на RED и сопоставьте его с логами.

#### ServiceDown

Critical: 1 минуту не снимаются метрики server/worker или у их Deployment нет доступных реплик. В Compose проверьте `docker compose ps` и `docker compose logs server worker`; в K8s — Targets, `kubectl -n gophprofile get deploy,pods` и события подов.

#### DeadLetterQueueGrowing

Warning: в `avatars.dlq` есть сообщения либо счётчик отправок в DLQ вырос за 10 минут; без дополнительного ожидания. Найдите причину по `message_id` в логах воркера. Повторно отправляйте сообщения только после устранения причины и проверки их содержимого.

#### ProcessingBacklog

Warning: `avatars.processing` больше 50 сообщений 5 минут. Проверьте число consumers, длительность обработки на RED и загрузку worker.

#### OutboxBacklog

Warning: больше 100 ожидающих событий в outbox 5 минут. Проверьте связь server с RabbitMQ, breaker `broker` и ошибки relay в логах.

#### CircuitBreakerOpen

Critical: за последнюю минуту breaker был `open` хотя бы раз и ни разу не был `closed`, и это условие держится ещё минуту. Так алерт ловит повторные открытия и не срабатывает на короткий сбой или ожидание без трафика в `half-open`. Проверьте зависимость по метке `name`, `/health` и логи переходов. Открытый breaker S3 даёт быстрый 503; при отказе публикации события остаются в outbox, сервер переподключается к RabbitMQ без перезапуска. Breaker закрывается после успешных пробных вызовов.

#### Алерты Kubernetes

| Алерт kube-prometheus-stack | Порог | Что делать |
|---|---|---|
| `KubePodCrashLooping` | Warning: `CrashLoopBackOff` наблюдается в скользящем окне 5 минут в течение 15 минут. | `kubectl describe pod` и `kubectl logs --previous`: проверьте OOM, пробы, Secret, доступность зависимостей и версию схемы. |
| `KubeHpaMaxedOut` | Warning: текущее число реплик равно максимуму HPA 15 минут, min и max различаются. | `kubectl describe hpa` и `kubectl top pods`: проверьте реальные CPU/RAM, requests, ошибки и задержки перед повышением max. |

**Проверка доставки алерта на локальном стенде.** В Compose выполните `docker compose stop worker`, дождитесь `firing` у `ServiceDown` на `/alerts` (около двух минут) и webhook в `docker compose logs alert-receiver`. Верните worker через `docker compose start worker` и дождитесь снятия алерта. В K8s на время проверки остановите обработку командой `kubectl -n gophprofile scale deploy/gophprofile-worker --replicas=0`, проверьте тот же алерт в Prometheus/Alertmanager, затем верните `--replicas=1` (dev). При нуле HPA не восстанавливает Deployment сам, поэтому вернуть реплику нужно вручную. Эти проверки прерывают обработку миниатюр на стенде.

Для `CircuitBreakerOpen` в `make test-alerts` покрыты три случая: повторное открытие, закрытие после восстановления и ожидание без трафика в `half-open`. На отдельном Compose-стенде можно остановить MinIO (`docker compose stop minio`) при повторяющихся запросах к существующему оригиналу, проверить быстрые 503 и состояние алерта, затем вернуть зависимость (`docker compose start minio`) и продолжить обращения до закрытия breaker. Без запросов breaker не проверяет восстановление.

Пороги K8s-алертов видны в Prometheus → Rules. На тестовом кластере `KubeHpaMaxedOut` можно проверить, удерживая HPA на максимуме дольше 15 минут; после снятия нагрузки подождите scale-down и проверьте, что алерт исчез. Для `KubePodCrashLooping` используйте отдельный тестовый под, чей процесс завершается с ошибкой и перезапускается, а не ломайте рабочий Deployment.

## Production-готовность

| Критерий | Реализация | Где |
|---|---|---|
| Graceful shutdown | Server снимает готовность и дренирует HTTP до остановки relay. Worker снимает готовность и отменяет начатый I/O; неподтверждённое сообщение RabbitMQ доставит повторно. | `cmd/server/main.go`, `cmd/worker/main.go`, `internal/worker/worker.go`, шаблоны Deployment |
| Circuit breaker | S3 и публикация в RabbitMQ: открывается после 5 последовательных сбоев или при ≥50% сбоев из ≥5 вызовов за 10 с. Через 15 с пропускает до 3 пробных вызовов; при открытом breaker relay сохраняет события в outbox. | `internal/breaker`, адаптеры `internal/storage/s3` и `internal/broker/rabbitmq` |
| Rate limiting | По IP: `RATE_LIMIT_RPS` для API, `UPLOAD_RATE_LIMIT` для загрузок через API и веб суммарно, 429 с `Retry-After`. Счётчик **на реплику**, общий предел зависит от балансировки и HPA. `X-Forwarded-For` учитывается только от доверенного прокси; локальный LoadBalancer может подменять IP клиента адресом сети Docker. | `internal/handlers/security.go`, `TRUSTED_PROXIES`, политики ingress |
| Ошибки API | Доменные ошибки отображаются в HTTP-коды (например, 400, 403, 404, 413); неожиданные детали остаются в логах. Открытый breaker S3 возвращает 503 с `Retry-After: 15`. | `internal/handlers/avatars.go`, `internal/handlers/respond.go` |
| Ресурсы | Requests и limits CPU и памяти заданы для приложения, зависимостей, миграций, ingress-nginx, metrics-server и стека мониторинга. Server и worker ограничены `1Gi` с `GOMEMLIMIT` ниже лимита по умолчанию: только буфер пикселей для 8000×8000 RGBA16 занимает около 488 МиБ. | `deploy/helm/gophprofile/values.yaml`, `values-dev.yaml` |
| Пробы | Startup и liveness — `/livez`, readiness — `/readyz` (зависимости и остановка). У worker пробы на порту метрик; готовность требует регистрации обоих consumers RabbitMQ и пропадает при потере любого из них. | `internal/health`, `templates/server.yaml`, `templates/worker.yaml` |
| PDB и rollout | PDB server и worker ограничивают добровольные эвикции (`maxUnavailable: 1`, в prod `minAvailable: 1`); у server `maxUnavailable: 0` на rolling update. | `templates/pdb.yaml`, `templates/server.yaml`, `values-prod.yaml` |
| HPA | Server: 70% CPU или 80% памяти от requests, 2–4 в dev / 2–10 в prod. Worker: 70% CPU, 1–2 / 2–6. Память Go может оставаться высокой после пика, что задерживает scale-down. | `templates/hpa.yaml`, values окружений |
| Безопасность | PSA `restricted`, non-root, read-only root FS, seccomp и drop capabilities; отдельные ServiceAccount без токенов и без выданных чартом RBAC-прав. NetworkPolicy пускают HTTP только от контроллера, метрики — из `monitoring`, egress — к DNS и нужным зависимостям. Секреты не в ConfigMap и не в аргументах процессов. | `deploy/k8s/namespace.yaml`, `templates/serviceaccount.yaml`, `templates/networkpolicy.yaml` обоих чартов |

Приложение проверяет magic bytes и размеры изображений, ограничивает файл 10 МиБ и валидирует `X-User-ID`. Ingress допускает 11 МиБ на тело запроса с multipart-обёрткой. `X-User-ID` идентифицирует пользователя в API, но не аутентифицирует его: на публичном стенде нужна аутентификация на входе.

### Бюджет остановки server

После сигнала `/readyz` сразу возвращает 503, а server ещё `SHUTDOWN_DELAY` (5 с) принимает запросы, пока обновляется маршрутизация. Затем он закрывает слушатель и даёт активным запросам до `SHUTDOWN_TIMEOUT` (125 с). По умолчанию окно покрывает 5 с на заголовки и до 120 с на HTTP I/O; меньший `SHUTDOWN_TIMEOUT` может снизить эти лимиты и при обычной работе. У обработчиков есть отдельный дедлайн контекста в 90 с: длительная загрузка должна успеть передать тело и сохранить файл и метаданные в этом окне. Дренирование не продлевает дедлайны запроса, клиента или ingress. По исчерпании окна server закрывает оставшиеся соединения и отменяет контексты запросов.

После HTTP server отменяет relay и даёт до 5 с фоновым службам и прерванным обработчикам на завершение. Пул БД закрывается после выхода обработчиков в пределах этих же 5 с. Ещё до 5 с отведено на отправку трейсов. Таймаут публикации в RabbitMQ (5 с) включает запись и ожидание подтверждения; отмена прерывает зависшую запись. Событие без подтверждения остаётся в outbox. Если брокер получил его, но подтверждение потерялось, повторная доставка возможна.

Общий бюджет server по умолчанию — 140 с; grace period в Helm и Compose — 150 с. При увеличении `SHUTDOWN_DELAY` или `SHUTDOWN_TIMEOUT` задайте `server.terminationGracePeriodSeconds` в Helm или `stop_grace_period` для server в Compose не меньше суммы обоих параметров, 10 с на остановку фоновых служб и трейсы, плюс запас на остановку контейнера. Worker прекращает приём и отменяет контексты активных попыток и backoff сразу по SIGTERM. На остановку подписок отведено до 15 с, на весь выход вместе с закрытием AMQP, БД, HTTP метрик и экспортом трейсов — до 25 с; grace period worker — 60 с в Helm и 30 с в Compose. CPU-декодирование и блокирующий `Close()` нельзя принудительно отменить контекстом: если общий бюджет исчерпан, процесс выходит с кодом 1, а RabbitMQ возвращает в очередь неподтверждённые доставки после разрыва соединения.

## Настройки

Флаги имеют приоритет над переменными окружения. В Helm несекретные значения задаются в `config`, учётные данные — через `secret`.

| Переменная | Флаг | По умолчанию | Кто читает |
|---|---|---|---|
| `DATABASE_DSN` | `-d` | обязательна | server, worker, migrate |
| `AMQP_URL` | `-amqp` | обязательна | server, worker |
| `S3_ENDPOINT` | `-s3-endpoint` | обязательна (`host:port`) | server, worker |
| `S3_ACCESS_KEY` / `S3_SECRET_KEY` | `-s3-access-key` / `-s3-secret-key` | обязательны | server, worker |
| `S3_BUCKET` / `S3_USE_SSL` | `-s3-bucket` / `-s3-use-ssl` | `avatars` / `false` | server, worker |
| `LOG_LEVEL` | `-log-level` | `info` | server, worker, migrate |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | `-otlp-endpoint` | пусто; в Compose `http://jaeger:4317` | server, worker |
| `TRACE_SAMPLE_RATIO` | `-trace-sample-ratio` | `1`, доля новых трейсов от 0 до 1 | server, worker |
| `METRICS_ADDRESS` | `-metrics-address` | `:9091` / `:9092` | server / worker |
| `MIGRATE_ON_START` | `-migrate-on-start` | `true`; в Helm `false` (миграции выполняет Job) | server, worker |
| `MIGRATE_WAIT` | `-wait` | `60s` | migrate |
| `ADDRESS` | `-a` | `:8080`; в Helm bind фиксирован на `:8080`, `service.port` меняет только порт Service | server |
| `MAX_UPLOAD_SIZE` | `-max-upload-size` | `10485760` байт | server |
| `WEB_DIR` | `-web-dir` | `./web` | server |
| `CORS_ALLOWED_ORIGINS` | `-cors-allowed-origins` | пусто | server |
| `RATE_LIMIT_RPS` / `UPLOAD_RATE_LIMIT` | `-rate-limit-rps` / `-upload-rate-limit` | `100` в секунду / `10` в минуту; `0` отключает лимит | server |
| `TRUSTED_PROXIES` | `-trusted-proxies` | пусто; CIDR доверенных прокси через запятую | server |
| `SHUTDOWN_DELAY` / `SHUTDOWN_TIMEOUT` | `-shutdown-delay` / `-shutdown-timeout` | `5s` / `125s` | server |
| `WORKER_PREFETCH` / `WORKER_MAX_RETRIES` | `-prefetch` / `-max-retries` | `10` / `5` | worker |

`WORKER_PREFETCH` задаёт только AMQP QoS на подписку (от 1 до 65535). В процессе worker одна подписка последовательно обрабатывает изображения, а отдельная подписка обслуживает удаления, не ожидая освобождения слота обработки. При незаданном `GOMEMLIMIT` worker использует мягкий лимит памяти Go в 700 МиБ, чтобы сборщик не удерживал декодированные буферы между большими PNG. Это не заменяет лимит контейнера в 1 ГиБ.

## Разработка и тесты

Go 1.26. Для запуска Go-процессов с локальными зависимостями выполните `test -f .env || make env`, затем `make up-deps`; в отдельных терминалах — `make run-server` и `make run-worker`. `make migrate` применяет встроенные миграции отдельно. `make build` собирает все три бинарника. Веб-интерфейс основан на [шаблоне курса](https://github.com/Yandex-Practicum/go-avatar-service-template) (MIT).

```sh
make test               # unit-тесты с -race
make cover              # покрытие unit-тестами без cmd/
make test-integration   # unit + интеграционные тесты; нужен Docker
make lint               # golangci-lint v2
make test-alerts        # тесты правил Prometheus и конфигов; нужен Docker
make helm-check         # helm lint и kubeconform; нужны Helm и Docker
make helm-scan          # Trivy для манифестов; нужны Helm и Docker
```
