# 操作手册：把 gin-demo 用 ArgoCD 部署到 forge 集群

这份手册记录"第一次从零部署"的步骤（已走通，留作参考）。项目代码、Dockerfile、chart、CI workflow、Application YAML 都已就绪；
建仓库/推代码/建 Application 这几步已经做过一次（2026-12-19 18:16 首次部署、19:09 第二版含 DB+OTLP）。
后续改代码只需要 `git push`，CI 自动构建并回写 tag，ArgoCD 自动同步。
**新增的日志/指标/数据库细节见 `docs/observability-db.md`。**

> 当前状态（2026-12-19 19:10 核对）：Application `gin-demo` 已建好（`Synced`/`Healthy`），Pod `gin-demo-xxxx` 在跑，  
> 入口 `http://forge-dev.mirai-wsl.net/gin-demo/` 走 ingress-nginx；镜像 `ghcr.io/mirai-zen/gin-demo:<tag>` public；  
> `observability` ns 里 Prometheus / Grafana / Loki / Promtail / Jaeger 都在，Prometheus 已开 OTLP 接收器；  
> 数据库 MySQL 在 WSL Docker 里（`host.docker.internal:3306`，库 `gin_demo`，表 `visits`）。  
> **请先看 docs/observability-db.md 了解日志/指标/数据库的接入方式**（本手册是"第一次从零部署"的步骤，现已走通，留作参考）。



---

## 第 0 步：建 GitHub 仓库并推代码（你选的是"你自己建仓"）

仓库名建议 `mirai-zen/gin-demo`，**public**（这样 ArgoCD 不需要 Repository Secret）。

1. 在 GitHub 建空仓库 `mirai-zen/gin-demo`（不勾 README/gitignore）。
2. 本地初始化并推送：

```bash
cd /Users/mirai/Code/go/gin-demo
git init -b main
git add .
git commit -m "feat: gin demo with otel + prometheus, helm chart, argocd"
git remote add origin git@mirai-zen:mirai-zen/gin-demo.git     # 用 mirai-zen 这个 SSH 别名（Port 443）
git push -u origin main
```

注意 remote 用 `git@mirai-zen:...` 而不是 `git@github.com:...`——你的 `~/.ssh/config` 里 `github.com` 是 `shaoxi-bot` 账号，`mirai-zen` 别名才是这个账号的 key。

1. **推送后马上确认两件事**：
   - GitHub → 仓库 → Settings → Actions → General：**Workflow permissions** 保持默认或 Allow；`packages: write` 在 workflow 里已声明，不需要改。
   - 推送会触发 `.github/workflows/ci-cd.yml`：build 镜像 → 推 `ghcr.io/mirai-zen/gin-demo:sha-<7位>` → 用 `GITHUB_TOKEN` 回写 `deploy/charts/gin-demo/values.yaml` 的 `tag` 并 commit 回 main。
   - 到 Actions 页面看这次 run 是否绿。**这一步没绿，后面不用做**。
2. **GHCR 包可见性**（关键，容易漏）：
   - 首次推送后到 `https://github.com/users/mirai-zen/packages/container/gin-demo/settings`  
     把 Package visibility 改成 **Public**（或确认是 public）。
   - 如果保持 private：需要在 `forge-dev` namespace 建 `kubernetes.io/dockerconfigjson` Secret，并在 chart 的 `imagePullSecrets` 里填名字（见文末「可选」）。
   - 目前 `gh auth status` 的 token 只有 `repo`/`gist`/`read:org`，**没有 `write:packages`**——但 CI 用的是仓库内置的 `GITHUB_TOKEN`，workflow 里写了 `permissions: packages: write` 即可，不需要你本地登录 GHCR。只有你想在 WSL 手动 `docker push` 时才需要 `gh auth refresh -s write:packages` + `docker login ghcr.io`。

---

## 第 1 步：在 ArgoCD 建 Application（你自己操作）

`deploy/argocd/application.yaml` 已经写好（`repoURL: https://github.com/mirai-zen/gin-demo.git`、path `deploy/charts/gin-demo`、目标 ns `forge-dev`、automated prune+selfHeal、`CreateNamespace=true`）。两种方式选一种：

**方式 A：kubectl apply（推荐）**

```bash
kubectl apply -f /Users/mirai/Code/go/gin-demo/deploy/argocd/application.yaml
```

确认 `kubectl` context 是 `kind-forge`（`kubectl config current-context`）。如果 Mac 的 kubeconfig 没指向集群，用 `ssh wsl` 在 WSL 上执行，把文件拷过去：

```bash
scp /Users/mirai/Code/go/gin-demo/deploy/argocd/application.yaml wsl:/tmp/
ssh wsl 'KUBECONFIG=/root/.kube/config kubectl apply -f /tmp/application.yaml'
```

**方式 B：ArgoCD UI**

浏览器开 `https://argocd.mirai-wsl.net`（自签证书点继续），登录 `admin` / 从 secret 取密码：

|                                                                                           |             |
| ----------------------------------------------------------------------------------------- | ----------- |
| \`kubectl -n argocd get secret argocd-initial-admin-secret -o jsonpath='{.data.password}' | base64 -d\` |
| → New App → 填：                                                                            |             |

- Application Name：`gin-demo`
- Project：`default`
- Sync Policy：Automatic（Prune、Self Heal 勾上，Create Namespace 在 Sync Options 里勾上）
- Repo URL：`https://github.com/mirai-zen/gin-demo.git`
- Revision：`HEAD`（或 `main`）
- Path：`deploy/charts/gin-demo`
- Cluster URL：`https://kubernetes.default.svc`
- Namespace：`forge-dev`  
  → Create。建完会几秒～3 分钟内自动 sync（ArgoCD 默认轮询）。

**sync 后看状态**：

```bash
kubectl get application -n argocd gin-demo -o wide
# 期望 SYNC STATUS=Synced，HEALTH STATUS=Healthy（首次可能要 30s~2min）
kubectl get all,ingress,servicemonitor -n gin-demo
```

如果 SYNC 报错，先看 `kubectl describe application -n argocd gin-demo` 的 Conditions/Events，或者 `kubectl -n argocd logs deploy/argocd-repo-server`（拉仓库/渲染 chart 失败会在这里）。常见原因：

- repoURL 写错、仓库是 private 但没配凭据（`ComparisonError: ... authentication required`）；
- chart 渲染失败（本地 `helm template deploy/charts/gin-demo` 已通过，不太可能）。

---

## 第 2 步：验证 Pod 与入口

```bash
kubectl get pods -n gin-demo -o wide          # 期望 gin-demo-xxxx 1/1 Running
kubectl logs -n gin-demo deploy/gin-demo --tail=20
```

日志应有 `gin-demo dev listening on :8080`。访问入口：

```bash
# Mac 上（注意 --noproxy，否则会被本机代理接管）
curl --noproxy '*' --resolve forge-dev.mirai-wsl.net:80:100.117.83.21 http://forge-dev.mirai-wsl.net/gin-demo/healthz
curl --noproxy '*' --resolve forge-dev.mirai-wsl.net:80:100.117.83.21 http://forge-dev.mirai-wsl.net/gin-demo/hello/forge
```

期望输出：

- `/healthz` → `{"db":"ok","service":"gin-demo","status":"ok","version":"dev"}`
- `/hello/forge` → `{"message":"hello, forge!","trace_id":"<32位hex>"}`

**数据库接口**（SQL 直接对接 MySQL，chart 用 `DATABASE_DSN` Secret 注入，见 `docs/observability-db.md`）：

```bash
curl --noproxy '*' --resolve forge-dev.mirai-wsl.net:80:100.117.83.21 -X POST 'http://forge-dev.mirai-wsl.net/gin-demo/visits/forge?note=demo'   # 写一行
curl --noproxy '*' --resolve forge-dev.mirai-wsl.net:80:100.117.83.21 http://forge-dev.mirai-wsl.net/gin-demo/visits                                  # 读最近 20 行
```

浏览器访问（可选）：Mac 的 `/etc/hosts` 加一行 `100.117.83.21 forge-dev.mirai-wsl.net`（需管理员权限），然后打开 `http://forge-dev.mirai-wsl.net/gin-demo/hello/forge`。

---

## 第 3 步：验证可观测性接入（这一步证明它接到了刚装的栈）

### 3.1 链路追踪 → Jaeger

每打一次 `/hello/forge` 会生成一个 `GET /hello/:name` 的服务器 span，OTLP/HTTP 发到 `tempo.observability.svc:4318`（2026-12-20 Jaeger 已换成 Tempo）。

```bash
curl --noproxy '*' --resolve forge-dev.mirai-wsl.net:80:100.117.83.21 http://forge-dev.mirai-wsl.net/gin-demo/hello/forge   # 多打几次
```

- 打开 Grafana `http://grafana.mirai-wsl.net` → Explore → **Tempo** 数据源，TraceQL `{resource.service.name="gin-demo"}` 或直接贴 trace_id，应看到 `GET /hello/:name` 的 span；也可直接访问 `http://tempo.mirai-wsl.net`。
- 或命令行：`curl 'http://tempo.mirai-wsl.net/api/search?q={resource.service.name="gin-demo"}&start=<unix_s>&end=<unix_s>'`（经 Ingress；集群内 `curl 'http://tempo.observability.svc:3200/api/search?...'`）。  
  |  |  |  
  | --- | --- |
- 排障：`kubectl logs -n forge-dev deploy/gin-demo | grep -iE 'traces|config'`；Pod 里 `nc tempo.observability.svc 4318` 应通；看 `kubectl -n observability logs tempo-0`。

> 说明：Jaeger v2 在 `observability` ns 里是 memory 存储，Pod 重启 trace 就没了，正常。  
> 注意 app 的 exporter 走明文 HTTP（`http://...:4318`），Jaeger 的 OTLP/HTTP 端口默认接受明文，OK。

### 3.2 指标 → Prometheus（ServiceMonitor）

chart 里带了 `ServiceMonitor`（`monitoring.coreos.com/v1`，selector 匹配 `app: gin-demo`，`namespaceSelector.matchNames: [forge-dev]`，endpoint `http` → `/metrics`）。Prometheus 的 `serviceMonitorSelector: {}`（空=全选）且 `serviceMonitorNamespaceSelector: {}`（全 ns），所以会自动发现。

```bash
# Mac 上能访问 Prometheus（hosts 已有 prom.mirai-wsl.net）
curl --noproxy '*' -H 'Host: prom.mirai-wsl.net' 'http://100.117.83.21/api/v1/targets?state=active' | grep -o 'gin-demo[^"]*' | head
# 或者直接在 Prometheus UI: http://prom.mirai-wsl.net/targets 找 job="gin-demo"
```

期望在 Prometheus 查询：`gin_demo_http_requests_total{namespace="forge-dev"}` 有数据，`gin_demo_http_request_duration_seconds_bucket` 有分位数。若没有：

- `kubectl get servicemonitor -n gin-demo`，`kubectl describe servicemonitor -n gin-demo gin-demo`；
- Prometheus 目标是 `namespace` 看 `forge-dev` 的 job 是否 DOWN；Service 端口名必须是 `http`（chart 里是）。
- 注意 `ServiceMonitor` 的 label 在 chart 里写了 `release: prometheus`（kube-prometheus-stack 默认的 selector；此处 selector 是空的所以非必需，但留着无妨）。

### 3.3 日志 → Loki（两条路：Promtail 采 stdout + 应用直推 OTLP）

- **Promtail 自动采 stdout**：`{namespace="forge-dev"}` 或 `{app="gin-demo"}`，日志行里带 `trace_id`。
- **应用直推 OTLP 日志**：Deployment 里的 `OTEL_EXPORTER_OTLP_LOGS_ENDPOINT=http://loki.observability.svc:3100/otlp/v1/logs`，Loki 里用 `{service_name="gin-demo"}` 查（带 `severity_text`、`detected_level` 等结构字段）。注意这条日志是 app 重新格式化过的 `request method=... route=... status=...`，与 stdout 那份内容相同、格式略异；**两份都会进 Loki，属重复**，以后二选一即可（要 trace_id 就留 Promtail；要结构化字段就留 OTLP，并在代码里把 trace_id 放 attributes）。

### 3.4 指标 → Prometheus（两条路：ServiceMonitor 拉取 + OTLP 推送）

- **拉取**：`gin_demo_http_requests_total{namespace="forge-dev"}`（来自 `/metrics`）。
- **推送（OTLP）**：`gin_demo_otlp_requests_total{job="gin-demo"}`、`gin_demo_otlp_request_duration_seconds_bucket`。需要 Prometheus 开 `web.enable-otlp-receiver`——已在 `/root/k8s/forge/observability/prometheus/values.yaml` 里设置 `prometheus.prometheusSpec.enableOTLPReceiver: true`（应用后 flag 为 true，POST `/api/v1/otlp/v1/metrics` 返回 200）。推送侧指标资源属性里会带上 `service_name`、`service_version`（由 `promoteResourceAttributes` 提升成标签）。

---

## （可选）如果 GHCR 包设为 private

1. 创建一个只读包 token（GitHub → Settings → Developer settings → Personal access tokens，勾 `read:packages`）。
2. 在 `forge-dev` ns 建 Secret：
   ```bash
   kubectl create ns forge-dev --dry-run=client -o yaml | kubectl apply -f -
   kubectl create secret docker-registry ghcr-pull -n gin-demo \
     --docker-server=ghcr.io --docker-username=mirai-zen --docker-password=<token>
   ```
3. chart 的 `values.yaml` 里 `imagePullSecrets: [{name: ghcr-pull}]`（提交到 Git，ArgoCD 会同步）。  
   或者直接把仓库设成 public，不用这步。

## （可选）把 3 分钟轮询变快

ArgoCD 默认 ~3 分钟.polling Git；GitHub webhook 从公网进不到你这台机器（只有 Tailscale 内网），所以只能缩短轮询：

```bash
kubectl patch cm argocd-cm -n argocd --type merge -p '{"data":{"timeout.reconciliation":"60s"}}'
kubectl rollout restart statefulset argocd-application-controller -n argocd
```

---

## 新增依赖（2026-12-19 这轮）

| 依赖/组件 | 版本/位置 | 说明 |
| --- | --- | --- |
| MySQL 驱动 `github.com/go-sql-driver/mysql` | v1.10.0 | 应用里面用 `database/sql` 直接连 |
| `go.opentelemetry.io/otel/sdk/log` | v1.48.0 | 日志 SDK，配 `otlploghttp` v0.24.0 推 Loki |
| `go.opentelemetry.io/otel/sdk/metric` + `otlpmetrichttp` | v1.48.0 | 指标 SDK，推 Prometheus OTLP 接收器 |
| Prometheus `enableOTLPReceiver` | observability/prometheus/values.yaml | 已 `helm upgrade` 生效，Prometheus Pod 滚动重启过一次 |
| DB Secret | ns `forge-dev` 的 `gin-demo-db`（key `DATABASE_DSN`） | 手建，**不在 Git 里**；ArgoCD 不会删它（它不由 Application 管理） |
| MySQL 库与账号 | 库 `gin_demo`、表 `visits`、用户 `gin_demo@%` | 在 WSL 的 mysql 容器里手工建 |

## 回滚 / 清理

```bash
kubectl delete application -n argocd gin-demo --cascade=foreground   # finalizer 会删掉 ns 里所有资源
# 如果 namespace 残留（rare）：
kubectl delete ns forge-dev
```

删除 Application 会按 finalizer `resources-finalizer.argocd.argoproj.io` 清理 Deployment/Service/Ingress/ServiceMonitor 和 `forge-dev` namespace。
