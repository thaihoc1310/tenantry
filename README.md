# Tenantry — nền tảng CaaS đa người dùng trên Kubernetes

Tenantry biến một cụm Kubernetes có sẵn thành nơi nhiều tổ chức (tenant) cùng dùng chung, mỗi tổ chức
tự lấy các môi trường Kubernetes riêng, cô lập với nhau, gọi là Workspace.

Nền tảng quản lý theo hai cấp:

- **Quản trị viên nền tảng** duyệt yêu cầu tạo tổ chức và cấp cho mỗi tổ chức một hạn mức trên cụm, một lần.
- **Tổ chức** tự mời thành viên, chia nhóm và tạo Workspace trong hạn mức đó qua portal, không phải chờ ai.

Mỗi Workspace gồm một hoặc nhiều Namespace dùng chung một hạn mức, có dải địa chỉ Pod riêng (Calico IPPool),
chính sách mạng chặn mặc định, và chạy trên node dùng chung hoặc node dành riêng cho tổ chức. Quyền trong
Workspace gán cho nhóm theo ba vai trò Owner, Developer, Viewer. Thành viên làm việc bằng `kubectl` (đăng
nhập Keycloak qua kubelogin) hoặc web console Headlamp, với chính tài khoản của mình.

Các ràng buộc cô lập được chính cụm kiểm tra ở mọi yêu cầu, kể cả khi người dùng thao tác trực tiếp bằng
`kubectl`:

- **Operator** dựng từng Workspace từ bản khai báo `PlatformWorkspace`: Namespace, hạn mức, phân quyền, mạng, Route.
- **Webhook** của operator tính hạn mức chung cho mọi Namespace của Workspace và gắn Namespace mới vào đúng Workspace.
- **13 luật CEL** (ValidatingAdmissionPolicy) chạy trong kube-apiserver chặn việc sửa nhãn chọn node, dải địa chỉ và các cấu hình khác do nền tảng đặt.
- **tenantry-proxy** đứng trước kube-apiserver, chỉ cho người dùng thấy Namespace của Workspace mình.

## Mã nguồn

| Thư mục | Nội dung |
|---|---|
| [`backend/`](backend/) | Go: Platform API, Provisioning Worker, Group Sync; PostgreSQL ([`migrations/`](backend/migrations/)); hợp đồng API [`openapi/tenantry.v1.yaml`](backend/openapi/tenantry.v1.yaml) |
| [`web/`](web/) | Portal: Vue 3, Element Plus, TanStack Query |
| [`operator/`](operator/) | Go, controller-runtime: operator, webhook, proxy và các CRD `tenantry.io` |
| [`deploy/charts/`](deploy/charts/) | Helm chart của backend, operator (kèm 13 luật CEL) và portal |
| [`deploy/cluster/`](deploy/cluster/) | Dựng nền cụm: Calico, cert-manager, Traefik, PostgreSQL, Keycloak, Headlamp, giám sát ([README](deploy/cluster/README.md)) |
| [`deploy/demo/`](deploy/demo/) | Dữ liệu và kịch bản demo |
| [`test/`](test/), [`web/e2e/`](web/e2e/) | Kiểm thử đầu-cuối và tải |
| [`docs/`](docs/) | Đặc tả sản phẩm, kiến trúc, ADR ([bản đồ tài liệu](docs/README.md)) |

## Chạy thử

`make help` liệt kê mọi lệnh. Trên máy phát triển:

```sh
make dev-up migrate-up seed   # PostgreSQL cục bộ, schema, dữ liệu mẫu
make run-api                  # Platform API
make run-web                  # portal ở http://localhost:5173
make test operator-test web-check
```

Dựng trên một cụm kubeadm thật: xem [`deploy/cluster/README.md`](deploy/cluster/README.md), rồi `make deploy-operator`
và `make deploy`.

## Ghi chú về tài liệu

Phần lớn `docs/` được viết cho bản đầu, khi phần trên cụm còn dựa vào Capsule. Bản hiện tại thay Capsule bằng
operator, webhook, luật CEL và proxy của riêng Tenantry. Chỗ nào tài liệu và mã nói khác nhau thì mã đúng.
