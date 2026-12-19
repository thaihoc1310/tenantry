# deploy/cluster — nền của Cluster

Dựng mọi thứ Tenantry cần trên một cụm kubeadm trần (IMPLEMENTATION-PLAN M1): storage, ingress, TLS,
PostgreSQL, Keycloak, OIDC cho kube-apiserver và Headlamp.

```sh
make cluster-up       # chạy lần lượt các script đánh số; chạy lại bao nhiêu lần cũng được
make deploy-operator  # build và cài tenantry-operator, tenantry-proxy và Ingress kube-a
make deploy           # cài tenantry-backend và tenantry-web lên nền này
make cluster-verify   # kiểm tra nền, operator và proxy; in PASS/FAIL từng mục
```

Mọi giá trị riêng của cụm (tên node, IP public, domain, phiên bản chart) nằm ở [`env.sh`](env.sh) và
đổi được bằng biến môi trường cùng tên. Mọi lệnh `kubectl`/`helm` của script đều ghim vào context
`KUBE_CONTEXT`, bất kể `kubectl config current-context` đang trỏ đâu.

## Các bước

| Script | Dựng gì | Namespace |
|---|---|---|
| `00-preflight.sh` | Kiểm tra công cụ, quyền cluster-admin, các node | — |
| `10-nodes.sh` | Label + taint `tenantry.io/compute-pool=system` cho system pool, label `shared-general` cho shared pool | — |
| `20-storage.sh` | csi-driver-nfs, StorageClass `standard` (mặc định) trên NFS | `kube-system` |
| `30-cert-manager.sh` | cert-manager, ClusterIssuer `letsencrypt-staging` và `letsencrypt` (DNS-01 qua Cloudflare) | `cert-manager` |
| `40-traefik.sh` | Traefik trên node ingress (hostPort 80/443, nhận PROXY protocol từ haproxy trên saic1), cert wildcard `*.mvp.tenantry.site` làm cert mặc định, app `demo` | `ingress-system`, `demo` |
| `45-split-dns.sh` | Bên trong cụm, các host của nền (`portal`, `auth`, `kube-a`, `console-a`, `*.mvp`) trỏ thẳng IP nội bộ của node ingress: CoreDNS cho Pod, `/etc/hosts` cho kube-apiserver | `kube-system`, node control-plane |
| `50-postgres.sh` | PostgreSQL (chart [`charts/postgres`](charts/postgres)), database `tenantry` và `keycloak`, Secret `tenantry-db` | `tenantry-system` |
| `60-keycloak.sh` | Keycloak (chart keycloakx), realm [`../keycloak/realm-tenantry.json`](../keycloak/realm-tenantry.json) | `keycloak` |
| `70-apiserver.sh` | kube-apiserver nhận token Keycloak, bật `PodNodeSelector` và `PodTolerationRestriction` | static Pod trên node control-plane |
| `85-headlamp.sh` | Headlamp tại `console-a.tenantry.site` | `headlamp-system` |

Bố trí trên 4 VM saic: `k8s-vm2` (saic2) vừa là control plane vừa là system pool và chạy Traefik;
`k8s-vm3` (saic3) là shared pool; `k8s-vm4` (saic4) để cấp node Dedicated. saic1 nằm ngoài cụm: giữ IP
public, chạy haproxy chuyển 80/443 sang Traefik, và là NFS server. Mọi Pod của nền chạy trên system
pool, trừ DaemonSet chạy trên mọi node. Mọi namespace ở mức Pod Security `restricted`, trừ `ingress-system`
(`privileged`, vì hostPort bị cấm ở cả `baseline` lẫn `restricted`).

## Làm tay một lần, trước `make cluster-up`

1. **Máy chạy script** có `kubectl`, `helm`, `openssl`, `curl`, `python3`, `ssh`, và một context
   kubeconfig có quyền cluster-admin (mặc định `tenantry-saic`, đổi bằng `KUBE_CONTEXT`). API server
   không ra internet: mở tunnel `ssh -f -N -L 16443:172.30.163.149:6443 saic1` và để context trỏ
   `https://127.0.0.1:16443` (cert của API server có SAN `127.0.0.1`).
2. **SSH vào các node** bằng chính tên node (`k8s-vm2`…, qua `ProxyJump saic1` trong `~/.ssh/config`),
   có `sudo` không hỏi mật khẩu. `70-apiserver.sh` và `45-split-dns.sh` sửa node control-plane
   (`CONTROL_PLANE_SSH`); `make deploy*` nạp image vào containerd của `SYSTEM_NODES`.
3. **NFS server** (saic1, ngoài cụm) export một thư mục cho dải IP các node, trong `/etc/exports`:

   ```
   /srv/tenantry 172.30.163.0/24(rw,sync,no_subtree_check,no_root_squash)
   ```

   `no_root_squash` là bắt buộc: driver tạo thư mục cho từng volume bằng root, rồi kubelet đổi
   group theo `fsGroup` để Pod không chạy root (PostgreSQL, Keycloak) ghi được.
4. **DNS trên Cloudflare**, kiểu A, chế độ *DNS only* (không bật proxy), tất cả trỏ về IP public
   (`PUBLIC_IP`): `*.mvp`, `portal`, `auth`, `kube-a`, `console-a` (dưới `tenantry.site`).
5. **API token Cloudflare** chỉ có quyền *Zone → DNS → Edit* trên zone `tenantry.site` (cert-manager
   dùng để tạo bản ghi TXT cho DNS-01). Lưu ở `~/.config/tenantry/cloudflare-token`, quyền `600`
   (đổi đường dẫn bằng `CLOUDFLARE_TOKEN_FILE`). Script đưa nó thẳng vào Secret qua pipe; không chép
   vào repo.
6. **Cửa vào trên saic1**: IP public gắn vào saic1, nên haproxy ở đó chuyển TCP 80 và 443 (không giải
   mã TLS) sang cổng 80/443 của node ingress, kèm `send-proxy-v2` (cấu hình ở
   `/etc/haproxy/haproxy.cfg`). Traefik chỉ tin header PROXY từ `EDGE_IP` (IP nội bộ của saic1), nhờ
   đó API vẫn thấy IP thật của người dùng cho rate limit; kiểm bằng `https://demo.mvp.tenantry.site`,
   app whoami in ra `X-Real-Ip`. Cổng 6443 không mở ra ngoài: quản trị qua tunnel SSH ở bước 1.

## Sau khi dựng

- **`make deploy-operator`** cần Go, Docker và SSH với quyền nạp image vào containerd trên
  `SYSTEM_NODES`. Các node là amd64: trên máy arm64, build bằng Docker của saic1 với
  `DOCKER_HOST=ssh://saic1 make deploy-operator` (cũng vậy với `make deploy`). Lệnh build hai image theo hash mã nguồn, cài chart native và cấu hình
  Ingress `kube-a`. Bước này thay cho `80-capsule.sh`. Khi nâng cấp cụm đã cài Capsule,
  cần gỡ Ingress cũ `capsule-system/capsule-proxy` trong đợt chuyển đổi để tránh trùng host.
- **Mật khẩu**, sinh lúc cài, nằm trong Secret, không ở đâu khác:

  ```sh
  kubectl -n keycloak get secret keycloak-realm -o jsonpath='{.data.DEMO_USER_PASSWORD}' | base64 -d      # alice, joe, bob, mallory
  kubectl -n keycloak get secret keycloak-realm -o jsonpath='{.data.PLATFORM_ADMIN_PASSWORD}' | base64 -d # admin (platform-admin)
  kubectl -n keycloak get secret keycloak-admin -o jsonpath='{.data.password}' | base64 -d                # admin của realm master
  ```

- **Trang admin Keycloak** không ra internet:
  `kubectl -n keycloak port-forward svc/keycloak-http 8080:80`, mở `http://localhost:8080/admin/`.
- **`make deploy`** cài Tenantry lên cụm: build image backend và portal, nạp vào containerd của các node
  `SYSTEM_NODES` qua ssh (chưa có registry; push lên Docker Hub là công khai), sinh Secret
  `tenantry-portal` một lần, rồi cài hai chart `tenantry-backend` (migrate trước, seed sau) và `tenantry-web`
  (Ingress `https://portal.<zone>`). Tag image là id của image, nên chạy lại mà không đổi gì thì không Pod
  nào khởi động lại.
- **Mailpit** (hộp thư giả nhận thư xác minh email của Keycloak) không ra internet:
  `kubectl -n keycloak port-forward svc/mailpit 8025:8025`, mở `http://localhost:8025`.
- **Realm**: `60-keycloak.sh` áp các thay đổi của `deploy/keycloak/realm-tenantry.json` vào realm đang chạy
  (`realm-sync.py`: cài đặt realm, role, client). User, group, membership và client secret giữ nguyên.
- **`make e2e`**: Playwright trên portal thật (đăng ký user mới, xác minh email qua Mailpit, xin tạo
  Organization, Admin duyệt). Mỗi lần chạy để lại các account `e2e…` và Organization của chúng.

## Let's Encrypt: staging và production

Mặc định là production (`CLUSTER_ISSUER=letsencrypt`). Khi dựng thử một cụm mới, dùng staging cho tới
khi mọi thứ chạy ổn, vì production giới hạn số cert mỗi domain mỗi tuần; cert staging thì trình
duyệt không tin:

```sh
CLUSTER_ISSUER=letsencrypt-staging make cluster-up
CLUSTER_ISSUER=letsencrypt-staging make deploy-operator
CLUSTER_ISSUER=letsencrypt-staging make deploy
CLUSTER_ISSUER=letsencrypt-staging make cluster-verify
```

Rồi chạy lại `make cluster-up`, `make deploy-operator` và `make deploy` không có biến đó để chuyển
sang production. Certificate đổi issuer thì
cert-manager xin lại cert; cấu hình xác thực của kube-apiserver bỏ phần CA staging và được nó tự nạp
lại (không restart); Headlamp nhận bộ root mới và khởi động lại.

## Rollback kube-apiserver

`70-apiserver.sh` là bước duy nhất khởi động lại kube-apiserver, và chỉ lần đầu. Nó lưu manifest cũ
vào `/etc/kubernetes/tenantry-backups/` trên node (ngoài `manifests/`), và nếu kube-apiserver mới không
sẵn sàng trong 3 phút thì tự đặt lại manifest cũ. Nhật ký ở `apiserver-patch.log` cùng thư mục.

Gỡ hẳn OIDC và hai admission plugin, trả về manifest kubeadm đã viết:

```sh
deploy/cluster/rollback-apiserver.sh
```

Xem trước cấu hình xác thực mà không thay đổi gì: `deploy/cluster/70-apiserver.sh --print`.

## Giới hạn đã biết

- **`kubeadm upgrade` viết lại manifest của kube-apiserver** và làm mất `--authentication-config` cùng
  hai admission plugin. Sau mỗi lần upgrade, chạy lại `70-apiserver.sh`.
- **Realm chỉ được import một lần** (`--import-realm` bỏ qua realm đã có): sửa
  `realm-tenantry.json` sau đó không tự áp vào Keycloak. Sửa trong trang admin rồi export về file.
- **NFS không ép dung lượng** (PVC chỉ là con số tính quota) và là một điểm chết; tenant ghi đầy
  export thì central plane cũng hết chỗ (architecture/05 §9).
- **Một Pod Traefik** giữ hostPort: mỗi lần nâng cấp Traefik mất vài giây truy cập.
- **Không có hairpin NAT trên saic**: từ trong mạng nội bộ không gọi được IP public của chính nó.
  `45-split-dns.sh` bù lại cho Pod và kube-apiserver; một tiến trình khác trên node (không qua
  CoreDNS, không có dòng `/etc/hosts`) gọi các host đó sẽ treo.
- **Admin `master` của Keycloak là admin tạm** (`KC_BOOTSTRAP_ADMIN_*`), Keycloak cảnh báo trong log.
