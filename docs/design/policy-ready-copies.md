# PolicyReady theo bản sao, không chờ status của GlobalTenantResource

Trạng thái: bản thiết kế, chưa có code. Không đưa lên bench-b1 trước khi chiến dịch benchmark xong; sau đó đo B5 trước/sau riêng.

## Vấn đề

`subreconciler.Policy` (operator/internal/subreconciler/policy.go) chỉ chạy `Replicas.Missing` sau khi `capsuleReady(rep)` thấy điều kiện Ready của GlobalTenantResource (GTR) là True cho generation hiện tại. Ngoại lệ duy nhất là `raceOnly`: Ready=False chỉ vì race của Capsule, status đã quan sát generation hiện tại, trong 2 phút.

Số đo cho thấy cách chờ này là nút thắt chính:

- B1 tuned r1: các điều kiện khác của Workspace Ready trong khoảng 5 s ở mọi đoạn. Riêng PolicyReady tăng theo n: p50 40 s ở Ws 0–99, 659 s ở 400–499, 1149 s ở 900–999. Ready của Workspace bằng PolicyReady.
- C4 tuned/capsule/r1 (Capsule trần, cùng GTR như operator render): bản sao LimitRange/NetworkPolicy có mặt ở mọi Namespace sau khoảng 16 s, GlobalResourceQuota áp hard sau 2,7 s, còn điều kiện Ready của GTR trễ tăng tuyến tính (p50 196 s, max 454 s ở 300 tenant).

Suy ra, chưa kiểm bằng log: bản sao do controller `replications/namespace-trigger` của Capsule tạo, theo sự kiện Namespace. Điều kiện Ready do controller GTR ghi, controller này tự hẹn lại theo `resyncPeriod` 60 s cho từng GTR (docs/report/namespace-latency.md). Giả thuyết (chưa chứng minh bằng metric workqueue của Capsule): khi số GTR tăng, hàng đợi của controller GTR dài ra, nên status tụt hậu dù việc sao chép đã xong. Dù cơ chế là gì, số đo cho thấy operator đang chờ Capsule báo cáo, không phải chờ Capsule sao chép.

## Thiết kế

Khi `replicas != nil` (luôn đúng với manager hiện tại), bản sao có thật quyết định PolicyReady. Status của GTR chỉ còn hai vai trò: báo lỗi thật, và chứng minh bản sao là bản mới khi spec đã đổi.

Thứ tự trong `Policy`, phần GTR:

1. Apply GTR như hiện nay.
2. Đọc status GTR, xếp vào một trong ba loại:
   - **Lỗi thật**: status quan sát generation hiện tại (`status.observedGeneration` và `observedGeneration` của điều kiện, nếu có, đều bằng generation), Ready=False, reason khác `Reconciling`, và có ít nhất một item lỗi với message không thuộc `raceMessages`. Kết quả: `failed(ReasonCapsuleNotReady)` như hiện nay, kèm message của item. Tuổi của status không xét ở đây.
   - **Spec chưa được quan sát**: `generation > 1` và (`status.observedGeneration` khác generation, hoặc Ready chưa True). Kết quả: chờ tới khi Capsule báo Ready=True cho generation hiện tại. Race không đủ: race có thể đã giữ lại bản sao nội dung cũ. Lỗi không phải race vẫn xét trước, ở loại thứ nhất. Xem phần "Spec đổi".
   - **Còn lại**: chưa có status, chưa có điều kiện, `Reconciling`, Ready=False chỉ vì race (bất kể tuổi), Ready=False mà không item nào lỗi (điều kiện chậm hơn item), hoặc Ready=True. Không chờ, đi tiếp.
3. Phần GlobalResourceQuota giữ nguyên (`capsuleReady(quota)` và so hard). Số đo không cho thấy nó chậm.
4. `replicated` → `Replicas.Missing` quyết định. Nếu đủ bản sao: Ready. Nếu còn thiếu và status GTR (generation hiện tại) chỉ báo race nhưng đã cũ hơn `replicationRaceGrace`: `failed(ReasonCapsuleNotReady)` như hôm nay, vì Capsule kẹt thật. Nếu còn thiếu mà chưa tới mức đó: chờ, nhìn lại theo `replicaSoon`/`replicaRetry`.

Hai thay đổi so với hôm nay, cả hai cùng lý do: status tụt hậu không phải lỗi khi bản sao đủ.

- "Ready=False mà không item nào lỗi": hiện nay quá 2 phút nó thành lỗi (detail "condition is behind").
- "Ready=False chỉ vì race" cũ hơn 2 phút: hiện nay cũng thành lỗi. Với status tụt hậu p50 196 s ở 300 GTR, một status race lúc bản sao đã đủ sẽ thường cũ hơn 2 phút. Từ nay hạn 2 phút chỉ tính khi bản sao còn thiếu.

Khi `replicas == nil` (chỉ có trong test cũ), giữ đường chờ status như hiện nay.

Đánh đổi đã chấp nhận: từ generation 2 trở đi, một race kẹt quá hạn vẫn hiện Progressing ("waiting for Capsule to reconcile") thay vì `CapsuleNotReady` qua `raceStuck`, vì cổng generation 2 chặn trước bước kiểm bản sao. Lúc viết, Capsule resync mỗi 60 s nên tạm chấp nhận được; từ khi đặt `resyncPeriod` 20 phút (mục dưới), cổng này giữ tối đa một chu kỳ resync cộng jitter, khoảng 22 phút, trừ khi nudge (mục Nudge) đưa Capsule reconcile sớm.

### Spec đổi: có mặt chưa đủ chứng minh bản sao là bản mới

`Missing` chỉ kiểm tra bản sao tồn tại, và nhớ Namespace đã đủ theo khoá `UID Namespace | tập Kind/name`. Khi nội dung rawItems đổi mà tên giữ nguyên (đổi luật mạng, nâng operator làm render khác), bản sao cũ vẫn "có mặt".

Có hai cách:

- **(A) Bắt buộc observedGeneration khi generation > 1** (đề xuất). Generation 1 là spec đầu tiên của GTR: mọi bản sao của GTR đó đều được tạo từ spec này, nên có mặt là đủ. Từ generation 2 trở đi (Apply đổi spec; Apply không đổi nội dung thì không tăng generation), chờ Ready=True của generation hiện tại. Diff nhỏ, không cần chuẩn hoá. Đường tạo Workspace, tức đường benchmark đo, luôn là generation 1. Cái giá: một lần đổi spec ở cụm nhiều GTR sẽ chờ status tụt hậu như hôm nay, vài phút với n lớn.
- **(B) So nội dung** bằng annotation băm: operator ghi `tenantry.io/render-hash` (băm của chính item) vào metadata của từng rawItem, `Missing` so annotation của bản sao với băm hiện tại, và khoá nhớ thêm băm. Chính xác cho mọi generation và tránh phải so spec có giá trị mặc định do apiserver điền (NetworkPolicy `policyTypes` và `protocol`, LimitRange tự điền `defaultRequest`, quantity "500m"/"0.5"). Cần kiểm trước là Capsule 0.15.2 giữ annotation của rawItem trên bản sao. So spec trực tiếp không có băm thì không đề xuất: dễ lệch mãi vì giá trị mặc định, Workspace kẹt Provisioning.

Đề xuất làm (A) trước. Làm (B) khi việc đổi spec trên cụm lớn trở thành vấn đề thật.

(A) chỉ có ích nếu GTR do operator tạo đứng ở generation 1 suốt quá trình tạo Workspace. Kiểm trên bench-b1 (C4 tuned/tenantry/r1, 07:43): GTR `c4t-00000` có generation 1, observedGeneration 1. Ảnh chụp 5 phút một lần trong run này (`runs/C4/tuned/tenantry/r1/snap`) sẽ cho biết có GTR nào lên generation 2 không (webhook của Capsule, hay một lần Apply thứ hai). Nếu có, (A) không chạm đường đo được, và phải dùng (B) hoặc một luật "generation đầu tiên Capsule quan sát".

Bản sao không mang annotation nào (GTR của operator không đặt annotation trên rawItem), nên (B) vẫn cần kiểm Capsule có giữ annotation của rawItem hay không.

Trường hợp biên của (A): GTR bị xoá rồi tạo lại (drift test) quay về generation 1. `pruningOnDelete: true` xoá bản sao cũ, và nội dung render vẫn như cũ, nên có mặt vẫn đúng.

### replicaRetry 30 s: có nên đổi thành watch có lọc?

Hiện nay `Missing` đọc thẳng apiserver (không cache), nhìn lại mỗi 2 s trong phút đầu (`replicaSoon`, `replicaSoonFor`), sau đó mỗi 30 s (`replicaRetry`). Sự kiện bản sao xuất hiện không đánh thức Workspace: sự kiện đó không chạm tới Namespace, GTR hay GRQ.

Đề xuất: **chưa đổi thành watch.**

- Ở C4, bản sao có mặt sau khoảng 16 s, nằm trong chế độ 2 s, nên độ trễ thêm tối đa khoảng 2 s.
- Khoảng 30 s chỉ áp dụng khi Capsule chậm hơn 1 phút. Nếu số đo tenantry (C4 tenantry r1, B1 quá tải) cho thấy bản sao hay đến sau 1 phút, cách rẻ nhất là đặt `replicaRetry` bằng `recheck` (5 s) hoặc nới `replicaSoonFor`.
- Watch có lọc (metadata-only, cache theo `ByObject` với selector `projectcapsule.dev/created-by=replications`, nhãn Capsule 0.15.2 đặt trên mọi bản sao, thấy trên bench-b1; `capsule.clastix.io/managed-by` mang tên Tenant, tức tên Workspace, dùng để enqueue) cho độ trễ gần 0 và bỏ được việc thăm dò. Đổi lại phải có list/watch LimitRange và NetworkPolicy toàn cụm, một cache mới, và phụ thuộc vào nhãn Capsule đặt lên bản sao. Chỉ đáng làm khi số GET của `Missing` hiện rõ trên metric apiserver.

### Apply GTR trước Namespace

C4 tuned/tenantry/r1: 26/300 Workspace có toàn bộ bản sao đến muộn (35–283 s), không ca nào trùng Workspace có race. Chế độ capsule của runner tạo GTR trước Namespace và không có ca nào như vậy. Operator thì tạo Namespace ở bước 3, rồi mới apply GTR ở bước 4 (policy).

Mã nguồn Capsule v0.15.2 khớp với giả thuyết:

- Controller `capsule/replications/namespace-trigger` (internal/controllers/resources/namespace_trigger.go:140–152) chỉ nhận sự kiện tạo Namespace có nhãn Tenant. `CreatedAfterPredicate` bỏ mọi Update (pkg/runtime/predicates/created_after.go:35–47). Nó liệt kê GTR bằng `r.client.List` (namespace_trigger.go:205), tức client có cache của manager (namespace_trigger.go:95).
- Một GTR chưa có trong cache lúc sự kiện được xử lý sẽ bị bỏ qua mà không lỗi và không requeue (namespace_trigger.go:86–91, 211). Namespace đó chỉ có bản sao khi controller `capsule/replications/globaltenantresource` tự reconcile GTR (internal/controllers/resources/global.go:84, requeue theo `resyncPeriod` ở global.go:135). Dưới tải, việc này mất hàng phút.

Thay đổi: controller gọi `subreconciler.ApplyReplication` (chỉ render.Replication kèm owner ref) ngay trước bước Namespaces. Lỗi ở lần apply này bị bỏ qua, vì bước policy apply lại trong cùng pass và báo lỗi. Thứ tự các bước còn lại giữ nguyên. Không chuyển cả `Policy` lên trước: trước khi có Namespace, phép kiểm bản sao đúng một cách rỗng. `Policy` vẫn kiểm status và bản sao sau bước Namespaces. Lần apply thứ hai trong `Policy` bị memo của `Apply` bỏ qua (cùng nội dung, cùng resourceVersion), chỉ tốn một lần đọc cache.

Ngoại lệ hiếm: tạo lại Workspace trùng tên khi GTR của Workspace cũ còn Terminating (finalizer không còn chờ GTR, xem IMPLEMENTATION-PLAN §4.3). `ApplyReplication` không apply lên GTR đang xoá và trả `errReplicationTerminating`; lần gọi sớm bỏ lỗi này, nên các Namespace của Workspace mới có trước GTR của nó. Kết quả vẫn đúng: `Policy` báo `PolicyReady=False` reason `Progressing` tới khi GTR cũ mất, rồi apply GTR mới, và bản sao đến qua reconcile của GTR (chậm hơn đường namespace-trigger).

## Kiểm thử

Unit trong policy_test.go, với client giả có hoặc không có bản sao:

1. Generation 1, chưa có status, bản sao đủ → Ready.
2. Generation 1, `Reconciling`, thiếu bản sao → chờ, message "copy the Namespace defaults", `After` = `replicaSoon`.
3. Generation 1, Ready=False, item lỗi webhook → `CapsuleNotReady`.
4. Generation 1, Ready=False, không item lỗi, quá 2 phút, bản sao đủ → Ready (hôm nay là lỗi).
4b. Generation 1, Ready=False chỉ vì race, quá 2 phút, bản sao đủ → Ready (hôm nay là lỗi).
4c. Generation 1, Ready=False chỉ vì race, quá hạn `replicationRaceGrace`, thiếu bản sao → `CapsuleNotReady`.
4e. Generation 1, Ready=False chỉ vì race, 3 phút (trong một chu kỳ resync), thiếu bản sao → chờ.
5. Generation 2, `observedGeneration` 1, bản sao đủ → chờ.
6. Generation 2, `observedGeneration` 2, Ready=True, bản sao đủ → Ready.
6b. Generation 2, `observedGeneration` 2, Ready=False chỉ vì race, bản sao đủ → chờ (bản sao có thể là nội dung cũ).

Nudge (nudge_test.go): thiếu bản sao một giờ → chờ `replicaRetry`, không nudge; nudge đầu → annotation = thời điểm đó, generation 1; 30 s sau → không; Capsule xoá annotation, 40 s sau → vẫn không; 61 s sau → nudge lần hai; annotation còn mới từ process khác → không; GTR không còn → patch lỗi, vẫn được nhớ. TestRaceHeld: chỉ generation ≥ 2, báo về spec hiện tại, Ready=False không phải Reconciling, chỉ race hoặc không item lỗi, quá 30 s. Bỏ phần nhớ trong `Replicas`, hoặc thêm lại nudge ở `replicated`, thì test đỏ. Envtest TestWorkspaceSkipsUnchangedApplies: sau một nudge, pass kế apply lại (resourceVersion đổi) mà annotation còn, generation 1. Envtest TestWorkspaceNudgesRacedReplication: GTR lên generation 3 (spec bị sửa rồi operator đặt lại), Capsule báo race trên generation đó từ 1 phút trước → pass kế đặt annotation, generation giữ nguyên, `PolicyReady` Progressing; bỏ lời gọi trong `Policy` thì test đỏ.

Envtest: TestReplicationBeforeNamespaces ghi thứ tự Apply của pass đầu tiên và đòi GTR đứng trước Namespace đầu tiên; bỏ dòng ApplyReplication thì test đỏ (Tenant, Namespace, GlobalTenantResource). Các envtest khác giữ nguyên. Trên lab chạy TestDrift (đường GTR bị xoá, tạo lại) và TestSchedulingStatus. Sau chiến dịch: B5 trước/sau trên bench-b1, cùng image Capsule, đo phân bố PolicyReady theo đoạn.

## resyncPeriod của GlobalTenantResource (after2, 07/12)

`render.Replication` đặt `spec.resyncPeriod` = `render.ReplicationResync` (20 phút, ghi dạng `20m0s` như `metav1.Duration` in ra, để Capsule ghi lại spec không đổi gì). Lý do: ở vài trăm GTR, riêng các lần resync 60 s mặc định đã lấp đầy QPS client mà các webhook đọc Namespace của Capsule dùng chung (B5-after: ba webhook đó ghim ở QPS 40 từ λ 0,05). Chọn 20 phút theo phép chiếu của A (thesis data/repro-capsule-resync): ở N 1000, λ 0,1, chu kỳ 10 phút vẫn cho ~95 GET Namespace/s, quá ngưỡng ~80/s nơi độ trễ bản sao bắt đầu tăng; 20 phút cho ~62/s; 30 phút chỉ bớt thêm ~11/s mà kéo trường hợp xấu nhất của một bản sao thiếu từ 22 lên 33 phút. Namespace mới không chờ resync: namespace-trigger của Capsule sao chép theo sự kiện Namespace (C4-after: bản sao ~17 s sau khi tạo).

Cái chờ resync là status. Controller GTR của Capsule 0.15.2 ghi lỗi item vào status rồi không trả lỗi cho controller-runtime, nên không có requeue sớm; nó chỉ xem lại ở lần resync kế (chu kỳ + tới 10 % jitter), khi spec đổi, hoặc khi Tenant đổi selector. Kéo theo:

- `replicationRaceGrace` = 1,1 × `ReplicationResync` + 1 phút (23 phút): một race chỉ thành `CapsuleNotReady` khi bản sao còn thiếu sau trọn một chu kỳ resync. Hạn 2 phút cũ sẽ báo sai `CapsuleNotReady` cho Namespace mới của Workspace có status race cũ.
- `replicaSoon`/`replicaSoonFor`/`replicaRetry` giữ nguyên: chúng là nhịp hỏi lại bản sao, mà bản sao đến từ namespace-trigger chứ không từ resync.
- Bản sao bị xoá tay được Capsule đặt lại sau tối đa ~22 phút thay vì ~66 s.

### Nudge

Để Workspace không phải chờ resync khi một race giữ generation mới, operator "nudge" GTR: merge patch chỉ annotation `reconcile.projectcapsule.dev/requestedAt` = thời điểm hiện tại (RFC3339Nano, UTC, như `meta.TriggerRequestReconcileAnnotation` của Capsule). Controller GTR của Capsule 0.15.2 watch thay đổi giá trị này (`ReconcileRequestedPredicate`) và reconcile ngay; annotation không đổi generation (envtest kiểm: vẫn generation 1, và lần apply SSA kế của operator giữ annotation vì nó không thuộc field manager của operator). Nudge chỉ khi generation ≥ 2 và `replicationGate` giữ `PolicyReady` vì race (`raceHeld`): Capsule báo Ready=False trên spec hiện tại, không phải Reconciling, chỉ có lỗi race hoặc không item nào lỗi, quá `nudgeAfter` (30 s). Trường hợp này hiếm (spec GTR đổi, như lúc nâng cấp) và không thêm tải đáng kể.

Bản sao còn thiếu thì không nudge, dù chờ bao lâu:

- Gần như không được gì: bản sao không xoá được (webhook replications của Capsule từ chối cả cluster-admin), và lần tạo hỏng của namespace-trigger trả lỗi nên được controller-runtime retry với backoff, tự lành.
- Operator không phân biệt được "thiếu" với "chậm". Khi quá tải, nudge mọi GTR đang chậm là đưa lại resync 60 s đúng trên những GTR Capsule đang tụt sau, mỗi reconcile apply lại mọi item: vòng phản hồi dương trên cùng QPS mà namespace-trigger cần, và mở lại cuộc đua hai writer với namespace-trigger.
- Bản sao thật sự thiếu chờ resync 20 phút (tối đa ~22 phút với jitter); `replicationRaceGrace` vẫn là hạn trước khi báo `CapsuleNotReady`.

Tối đa một lần mỗi `nudgeEvery` (60 s) cho mỗi Workspace. Thời điểm nudge cuối được nhớ trong `Replicas` (cạnh `waiting`; xoá khi mọi bản sao đã có hoặc khi `Forget`; mất khi operator khởi động lại, tốn nhiều nhất một nudge thừa), không đọc lại từ annotation: Capsule xoá annotation trong defer của reconcile (`RemoveReconcileTriggerAnnotation`, global.go), và chính thay đổi đó đánh thức Workspace ngay (operator watch GTR với `ResourceVersionChangedPredicate`), nên chỉ dựa vào annotation thì sẽ nudge lại sau mỗi lần Capsule reconcile. Annotation còn mới (dưới 60 s, do process khác hay trước khi operator khởi động lại) cũng được tính. Lỗi patch chỉ được log (dòng lỗi riêng "could not ask Capsule to reconcile the replication"), không đổi kết quả của Workspace: nudge hỏng thì resync vẫn làm việc đó. Mỗi nudge thành công ghi một dòng log ("asked Capsule to reconcile the replication now", tên GTR, lý do) để tách số reconcile do nudge với do resync trong các lần chạy after2.

Trên bench-b1 (reset từ etcd rỗng, mọi GTR ở generation 1) số dòng log nudge phải là 0; bench ghi số này cho mỗi lần chạy C4.

Đường nâng cấp (lab, không ảnh hưởng bench-b1 vì reset từ etcd rỗng): operator mới apply `resyncPeriod` vào mọi GTR đang có, nên mỗi GTR lên generation 2 và `replicationGate` bắt mọi Workspace hiện có chờ Capsule báo Ready trên spec mới một lần. Capsule reconcile ngay khi generation đổi; nếu lần đó race, nudge (ii) đưa nó reconcile lại sau khoảng 30–90 s thay vì chờ resync kế (~22 phút). Trên lab vẫn nên deploy lúc vắng và chờ mọi Workspace Ready lại trước khi chạy test. TestDrift không phụ thuộc chu kỳ này (GTR bị xoá được operator tạo lại, generation 1, Capsule sao chép theo sự kiện tạo).

