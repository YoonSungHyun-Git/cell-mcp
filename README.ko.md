# cell-mcp

[English](README.md) | 한국어

로컬, Docker, WSL, 같은 네트워크(LAN)에 흩어져 있는 MCP 서버들을 수동 설정 없이 자동으로 묶어 단일 엔드포인트로 노출하는 Go 기반 MCP 게이트웨이입니다.

대용량 도구 응답이 LLM 컨텍스트 창을 왕복하지 않도록 **Zero-Copy Data Plane(`cell-ref://`)** 을 내장해, 기존 MCP 서버 코드를 수정하지 않고도 도구 간 데이터를 직접 전달할 수 있습니다.

---

## 왜 만들었나

MCP 서버를 여러 개 쓰다 보면 보통 세 가지 문제가 생깁니다.

1. **설정 중복**: Claude, Cursor, Antigravity 등 클라이언트마다 `mcp.json`과 포트/실행 커맨드를 계속 맞춰야 합니다.
2. **컨텍스트 포화**: 도구가 수십 개만 넘어가도 스키마만으로 토큰을 크게 잡아먹고, DB 조회나 로그처럼 수백 KB짜리 출력이 나오면 LLM이 그걸 읽고 다음 도구로 넘기는 과정에서 토큰 비용과 환각이 급증합니다.
3. **장애 전파**: 하위 `stdio` 프로세스 하나가 죽거나 응답이 멈추면 클라이언트 세션 전체가 꼬입니다.

`cell-mcp`는 DB나 외부 런타임 없는 단일 Go 바이너리(~15MB)로 이 세 가지를 게이트웨이 단에서 처리합니다.

---

## 아키텍처

인터랙티브 다이어그램은 [docs/architecture.html](docs/architecture.html) 을 브라우저로 열어 확인할 수 있습니다.

### 전체 구조

```mermaid
flowchart TD
    C["Upstream Clients<br/>(Antigravity, Claude, Cursor, Web UI, Peer Cell)"]
    C -->|"stdio / Streamable HTTP (/mcp) / Legacy SSE (/sse)"| M

    subgraph BIN["cell-mcp (Single Go Binary)"]
        M["Cell Membrane<br/>Bearer Auth · X-Cell-Hops Loop Guard · /api/v1/register · Web Dashboard (/)"]
        M --> R["Semantic Router<br/>BM25 + 3-gram<br/>direct / auto(50+) / meta / semantic"]
        M --> DP["Zero-Copy Data Plane<br/>cell-ref:// · LRU+TTL · SHA-256<br/>inspect / transform / pipe"]
        M --> D["Auto-Discovery (6 Providers)<br/>Local(3s)+LAN(/24) · Docker(Auto-Probe/WSL)<br/>mDNS(HMAC) · File/Plugin · mcp.json · Push API"]
        R --> O["Organelle Supervisors<br/>Per-server Goroutine · Circuit Breaker · Ping · Backoff Restart"]
        DP --> O
        D --> O
    end

    O -->|stdio| S1["Local MCP / mcp.json"]
    O -->|"HTTP / SSE / docker exec"| S2["Docker / WSL Containers"]
    O -->|"HTTP / SSE"| S3["LAN MCP Servers"]
    O -->|"HTTP + X-Cell-Hops"| S4["Peer cell-mcp Nodes"]
```

### Zero-Copy Data Plane 동작 흐름

기존 MCP는 도구 A의 출력이 무조건 LLM 컨텍스트를 통과해 도구 B로 넘어갑니다. `cell-mcp`는 임계치(기본 4KB) 이상 출력을 메모리에 잡아두고 LLM에는 핸들과 구조 요약만 넘깁니다.

```mermaid
sequenceDiagram
    participant LLM as LLM Client
    participant GW as cell-mcp (Data Plane)
    participant A as MCP A (bigdata)
    participant B as MCP B (summarize)

    LLM->>GW: call bigdata__generate_dataset(rows=3000)
    GW->>A: generate_dataset(rows=3000)
    A-->>GW: 476,008 bytes JSON (3,000 rows)
    Note over GW: LRU 저장 + SHA-256 계산 + 스키마/샘플 추출
    GW-->>LLM: Handle Card (~900B, ref="cell-ref://dd192a8e66")

    LLM->>GW: call cell__ref_transform(ref, region=="KR", sort_by="revenue")
    Note over GW: 게이트웨이 내부 결정론적 필터링 (LLM 토큰 0)
    GW-->>LLM: New Handle ("cell-ref://8b8a2a7601", 750 rows)

    LLM->>GW: call bigdata__summarize_dataset(rows="cell-ref://8b8a2a7601")
    Note over GW: 대상 InputSchema(array) 확인 후 원본 JSON 직접 주입
    GW->>B: summarize_dataset(rows=[...750 rows raw JSON...])
    B-->>GW: {"row_count": 750, "total_revenue": 36686000}
    GW-->>LLM: {"row_count": 750, "total_revenue": 36686000}
```

실측 기준(3,000행, 476KB JSON 생성 → 무결성 해시 검증 → 전체 집계 → KR 필터링 → 필터 집계):
- LLM 수신 크기: `476,008 B` → `~900 B` (약 99.8% 감소)
- Zero-Copy 직결 전송: `1.07 MB` (4회), 절감 추정 토큰: `416,277 tokens`
- 원본 대조: `SHA-256` 비트 단위 100% 일치

---

## 주요 기능

### 1. 자동 흡수 (Auto-Discovery)
- **로컬 + LAN 포트 스캔**: 로컬호스트(`127.0.0.1`)는 3초 주기로 빠르게 스캔하고, `-auto-lan`을 지정하면 같은 네트워크의 IPv4 `/24` 대역도 별도 백그라운드 루프로 스캔합니다. `initialize` 응답의 `serverInfo.name`을 파싱해 네임스페이스를 자동 부여하며, 여러 Provider가 같은 원격 URL을 발견해도 중복 연결하지 않습니다.
- **Docker 무라벨 프로빙, `/events` 스트림 & WSL 지원**: Unix 소켓/HTTP 연결 시 Docker Engine `/events`(`start`/`stop`/`die`) 스트림을 구독해 컨테이너 기동·종료를 즉시 반영합니다(CLI 환경에서는 주기 폴링으로 자동 폴백). `cell.mcp.enable=true` 라벨 없이 떠 있는 일반 MCP 컨테이너도 공개 포트를 자동 프로빙하며(DB/SSH 등 인프라 포트는 스킵), Windows에서는 `-docker-host wsl://Ubuntu`로 WSL 내부 네이티브 `dockerd` 컨테이너까지 스캔하고 `docker exec -i` 연결도 지원합니다.
- **셀프 등록 API**: `POST /api/v1/register`(원격 `http`/`sse`만 허용, RCE 방지를 위해 `stdio` 차단, TTL 하트비트 지원), `DELETE /api/v1/register/{name}`으로 임의 포트·경로·인증 토큰 서버를 동적 등록/해제합니다. `auth_token`이 필요합니다([보안 기본값](#보안-기본값) 참고).
- **파일 / 플러그인 / `mcp.json` 감시**: `cell.yaml` 핫리로드, 플러그인 폴더 내 매니페스트·실행 파일 감시, 기존 Claude/Cursor/VS Code의 `{"mcpServers": {...}}` JSON 자동 임포트를 지원합니다.
- **mDNS P2P 군집화** (`-mdns`, 메시 토큰 필요): 외부 라이브러리 없이 RFC 6762 `_cell-mcp._tcp.local.` mDNS 광고/탐색을 구현했습니다. 공지마다 피어 주소와 메타데이터, 시각을 포함한 `HMAC-SHA256` 증명을 붙여 공유 토큰 원문을 LAN에 노출하지 않고 검증하며, `X-Cell-Hops` 헤더로 다중 홉 순환 루프(`508 Loop Detected`)를 막습니다.

### 2. 트랜스포트 멀티플렉싱, 관측성 & 내장 대시보드
- 단일 HTTP 포트에서 **Streamable HTTP (`/mcp`)** 와 **Legacy SSE (`/sse`)** 를 동시에 서빙합니다. `-auto` 기본 바인딩은 `127.0.0.1:8080`입니다. 루프백 바인딩만으로는 브라우저에서 연 웹페이지가 게이트웨이에 요청을 보내는 것을 막지 못하므로 Host·Origin 검사를 함께 적용합니다([보안 기본값](#보안-기본값) 참고).
- 브라우저에서 `http://127.0.0.1:8080/` 을 열면 별도 빌드나 외부 리소스 없이(오프라인 동작) 네 개 탭을 볼 수 있습니다.
  - **Overview**: 문제가 있을 때만 나타나는 알림(격리·중지·저하·호출 실패가 많은 서버, 마지막 오류, 다음 재연결까지 남은 시간, **Retry now**), 요약 줄(정상 서버 수, 분당 호출, 오류율, p95 응답시간과 각 집계 구간), **What clients see**(하위 도구 몇 개가 게이트웨이 도구 몇 개로 클라이언트에 보이는지, 라우팅 모드와 meta 전환 기준, 컨텍스트에서 아낀 토큰 추정치), 동기화·재시도·lease 시간을 함께 보여 주는 서버 표(문제 서버가 먼저), 최근 1시간 분당 호출, p95 기준 느린 도구, 최근 1시간 **Activity**(브레이커, 재연결, 상태 변화, 오류율 경고, 등록, 피어, 라우팅·설정 변경), **Mesh**와 **Access and policy** 요약, 데이터 플레인 메모리·디스크 사용량
  - **Servers**: 전체 서버의 상태, 탐색 출처, 분당 호출, 최근 5분 오류율, p95. 행 메뉴에서 Retry now, View errors, Detach를 고를 수 있고 **Add server**로 HTTP/SSE 서버를 등록합니다.
  - **Tools**: 이름이나 설명으로 검색하고, 입력 스키마로 만든 폼(또는 JSON)으로 도구를 실행합니다. `readOnlyHint`가 없는 도구는 실행 전에 경고를 보여 줍니다. 결과와 걸린 시간, 선택한 도구의 응답시간 분포, 오류 많은 순 도구별 메트릭을 보여 줍니다.
  - **Data plane**: 메모리·디스크 쿼터, 최근 1시간 메모리 사용량, 블롭·전송 카운터
- Bearer 토큰은 현재 탭의 `sessionStorage`에만 보관합니다. **Connect a client**는 `/mcp`, `/sse`, 등록 URL을 보여 줍니다.
- `POST /api/v1/servers/{name}/retry`는 재연결을 기다리는 서버의 남은 백오프를 건너뜁니다(`202`, 기다리는 중이 아니면 `409`). 다른 제어 엔드포인트와 같은 규칙을 따릅니다. `/status`는 기다리는 서버에 `next_retry_at`, TTL로 등록된 서버에 `lease_ends_at`, 게이트웨이 `tools/list` 크기인 `client_tools`, 그리고 `access` 항목(바인드 주소, 토큰 필요 여부, 허용된 Origin·Host, 정책 규칙, 정책으로 숨겨진 도구 수)을 보여 줍니다. 토큰 값 자체는 포함하지 않습니다.
- `GET /api/v1/events[?window=<초>&limit=<개수>]`는 최근 활동 이벤트를 최신순으로 돌려줍니다. 메모리에 최근 500개만 보관하며 재시작하면 초기화됩니다.
- `/status`에는 응답시간 히스토그램, 고정 버킷으로 추정한 p50/p95/p99, 서버별 합계가 포함됩니다. `GET /api/v1/metrics/history[?window=<초>]`는 10초 간격 샘플을 최대 1시간 분량 돌려줍니다. 샘플은 메모리에만 있어 재시작하면 초기화됩니다. 둘 다 다른 API와 같은 Bearer 토큰을 씁니다.

### 3. 컨텍스트 최적화, 접근 제어 & 장애 격리
- **적응형 라우팅 (`direct` / `auto` / `meta` / `semantic`)**: 도구 수가 임계치(기본 50개)를 넘으면 `auto` 모드가 자동으로 압축 모드로 전환합니다. `search_tools`, `execute_tool`은 상시 노출되어 새 MCP가 나중에 흡수돼도 클라이언트 재연결 없이 바로 검색·호출할 수 있습니다.
- **Zero-Copy Data Plane**: `cell__ref_inspect`(페이지네이션/JSONPath/grep), `cell__ref_transform`(필터/정렬/프로젝션/limit), `cell__ref_pipe`(JSON AST 기반 `$prev` 체이닝), `cell__ref_list`를 기본 제공합니다. 중첩 JSON Schema(`anyOf`/`oneOf` 포함) 재귀 타입 추론, `ImageContent` 바이너리 핸들화, 대용량 블롭 디스크 스필(`disk_spill_mb`, `max_disk_mb`) 및 주기적 TTL 자동 정리를 지원합니다.
- **도구 접근 정책 (`policy`)**: `policy.allow`, `policy.deny` 글롭 패턴(예: `*__delete_*`)과 `policy.read_only`(`ReadOnlyHint` 강제)를 `tools/list`, `search_tools`, `bind_tools`, 직접 호출, `execute_tool`, `cell__ref_pipe` 전체 경로에 일관 적용합니다.
- **Organelle 감독자**: 하위 서버마다 독립 고루틴, 주기적 `Ping`, `CircuitBreaker`, 지수 백오프 재시작을 적용해 특정 서버 장애가 전체 세션으로 번지지 않도록 격리합니다.

---

## 보안 기본값

보안 강화 릴리스에서 아래 기본 동작이 바뀌었습니다. 항목마다 이전 동작으로 돌리는 방법을 함께 적었습니다.

| 변경 | 이전 동작 | 복원 / 이전 방법 |
|---|---|---|
| `auth_token`이 없으면 `POST /api/v1/tools/call`, `POST /api/v1/register`, `DELETE /api/v1/register/{name}`이 `403`을 반환합니다. | 토큰 없이 열려 있었습니다. | 토큰을 설정합니다: `upstream.auth_token`, `-auth-token`, 또는 환경변수 `CELL_AUTH_TOKEN`. 신뢰할 수 있는 개인 PC에서 토큰 없이 계속 쓰려면 `upstream.allow_unauthenticated_control: true` 또는 `-allow-unauthenticated-control`을 지정합니다. |
| `POST /api/v1/tools/call`, `POST /api/v1/register`는 `Content-Type: application/json`만 받습니다(그 외 `415`). | 아무 Content-Type이나 받았습니다. | `Content-Type: application/json`으로 보냅니다. 대시보드는 이미 그렇게 보냅니다. |
| 루프백 주소에 바인딩한 경우 `Host` 헤더가 `localhost`, `127.0.0.1`, `::1`이 아니면 `403`을 반환합니다. | 모든 `Host`를 받았습니다. | 다른 이름은 `upstream.allowed_hosts`에 추가합니다(예: `["gw.internal"]`). `["*"]`이면 검사를 끕니다. 비루프백 바인딩에는 Host 제한이 없습니다. |
| `auth_token` 없이 HTTP/SSE를 비루프백 주소(예: `0.0.0.0`)에 바인딩하면 기동을 거부합니다. | 경고 로그만 남기고 기동했습니다. | 토큰을 설정합니다(`upstream.auth_token`, `-auth-token`, `CELL_AUTH_TOKEN`). 그래도 토큰 없이 실행하려면 `upstream.insecure_no_auth: true` 또는 `-insecure-no-auth`를 지정합니다. |
| `-auto`는 Docker와 `127.0.0.1`만 스캔합니다. LAN `/24` 스캔과 mesh/mDNS 피어링은 더 이상 켜지 않습니다. | `-auto`가 LAN 스캔, mesh, mDNS를 함께 켰습니다. | LAN 스캔은 `-auto-lan`, mDNS 피어링은 `-mdns -mesh-token <secret>`을 추가합니다. |
| mDNS 피어링에는 `mesh.auth_token`(또는 이를 물려받는 `upstream.auth_token`)이 필요합니다. | 토큰이 없으면 LAN의 모든 공지를 받아들였습니다. | 모든 노드에 같은 토큰을 설정합니다. 인증 없는 피어를 그래도 받으려면 `mesh.insecure_no_auth: true` 또는 `-insecure-no-auth`를 지정합니다. |
| mDNS 공지가 시각을 포함한 새 서명 형식을 씁니다. 수신 측 시계와 2분 넘게 차이 나는 공지는 거부합니다. | 증명이 셀 ID, 클러스터, 포트만 다뤘습니다. | 메시 노드를 한꺼번에 업그레이드하고 시계를 맞춥니다(NTP). 이전 버전과 새 버전 노드는 mDNS로 서로를 찾지 못합니다. `mesh.peers`에 직접 적은 피어는 영향이 없습니다. |
| Docker 이미지는 여전히 `-auto -addr 0.0.0.0:8080`으로 실행되므로 이제 토큰이 필요합니다. | 토큰 없이 기동했습니다. | `-e CELL_AUTH_TOKEN=<secret>`을 넘깁니다([Docker 실행](#docker-실행) 참고). |
| 브라우저 요청의 `Origin`이 게이트웨이 자신의 출처와 다르면 모든 엔드포인트(`/mcp`, `/sse` 포함)에서 `403`을 반환합니다. | Origin 검사가 없었습니다. | 신뢰하는 웹 출처를 `upstream.allowed_origins`에 추가합니다(예: `["https://my-ui.example"]`). `["*"]`이면 검사를 끕니다. `Origin`을 보내지 않는 클라이언트(MCP SDK, CLI, curl)는 영향이 없습니다. |
| `cell-ref://` 핸들은 만든 클라이언트 세션에 속합니다. 다른 세션은 목록 조회, inspect, transform, pipe, 도구 인자 전달 모두 할 수 없고, `cell__ref_list`의 사용량도 호출한 세션 것만 보여 줍니다. 핸들 ID는 16진수 32자로 길어졌습니다. Streamable HTTP 클라이언트가 다시 연결하면 새 세션이 되어 이전 세션의 핸들을 쓸 수 없습니다. stdio와 레거시 SSE 연결은 연결마다 별도 범위를 갖고, `POST /api/v1/tools/call` 호출끼리는 하나의 별도 범위를 공유합니다. | 모든 클라이언트가 모든 핸들을 조회·사용할 수 있었습니다. | 공유로 되돌리는 설정은 없습니다. 핸들은 만든 세션 안에서 쓰고, 다시 연결한 뒤에는 원본 도구를 다시 호출합니다. 핸들은 여전히 `dataplane.ttl`이 지나면 만료되며, 메모리·디스크 상한은 모든 세션이 함께 씁니다. |

예시:

```yaml
upstream:
  transport: "http"
  address: "127.0.0.1:8080"
  auth_token: "${CELL_AUTH_TOKEN}"
  allowed_hosts: []                     # 기본값: 루프백 바인딩이면 루프백 이름만 허용
  allowed_origins: []                   # 기본값: 같은 출처만 허용
  allow_unauthenticated_control: false  # true면 이전처럼 제어 API를 토큰 없이 엽니다
  insecure_no_auth: false               # true면 auth_token 없이 비루프백 바인딩을 허용합니다
mesh:
  auth_token: "${CELL_MESH_TOKEN}"      # mdns.enabled 사용 시 필수
  insecure_no_auth: false               # true면 인증 없는 mDNS 피어를 받아들입니다
```

---

## 디렉토리 구조

```text
cell-mcp/
├── cmd/
│   ├── cell-mcp/          # 메인 CLI 바이너리
│   └── mock-mcp/          # 테스트 및 대용량 Zero-Copy 데모용 Mock MCP 서버
├── docs/
│   └── architecture.html  # 인터랙티브 아키텍처 다이어그램
├── configs/
│   └── cell.example.yaml  # 전체 옵션 예시 설정 파일
└── internal/
    ├── cell/              # Cell 오케스트레이터, Organelle 감독자, 대사/Zero-Copy 브릿지
    ├── config/            # YAML/JSON 파서, 환경변수 치환, 기본값/검증
    ├── dataplane/         # Zero-Copy LRU+TTL 저장소, 프로파일러, 스키마 인식 역참조, 변환기
    ├── discovery/         # Static, FileWatch, PluginDir, MCPJSON, Docker, PortScan, Push, mDNS
    ├── health/            # Circuit Breaker, 지수 백오프
    ├── membrane/          # 상위/하위 트랜스포트, REST 제어 API, 내장 웹 UI
    ├── mesh/              # RFC 6762 mDNS 코덱/브로드캐스터, HMAC 증명, 전이적 Hop 가드
    ├── protocol/          # 네임스페이스 코덱 ({server}__{name}, cell://{server}/resource?uri=...)
    └── registry/          # 도구/리소스/프롬프트 카탈로그, BM25+3-gram 시맨틱 라우터
```

---

## 설치 및 실행

### 바이너리 바로 내려받기

[GitHub Releases](https://github.com/YoonSungHyun-Git/cell-mcp/releases/latest)에서 OS/아키텍처별(`linux`/`darwin`/`windows`, `amd64`/`arm64`) 단일 바이너리와 `checksums.txt`를 바로 내려받을 수 있습니다.

### 소스에서 빌드

Go 1.25 이상이 필요합니다.

```bash
go build -o bin/cell-mcp ./cmd/cell-mcp
go build -o bin/mock-mcp ./cmd/mock-mcp
```

`go install`로 설치할 수도 있습니다(v1.4.0 다음 릴리스부터 가능합니다. 이전 태그는 모듈 경로가 달랐습니다).

```bash
go install github.com/YoonSungHyun-Git/cell-mcp/cmd/cell-mcp@latest
```

### Docker 실행

```bash
docker build -t cell-mcp .
docker run --rm -p 8080:8080 -e CELL_AUTH_TOKEN=change-me cell-mcp
```

컨테이너는 `0.0.0.0:8080`에서 수신하므로 `CELL_AUTH_TOKEN` 없이는 기동하지 않습니다. 클라이언트는 `Authorization: Bearer change-me`를 보냅니다.

### 무설정 자동 흡수 게이트웨이로 실행

```bash
# 로컬 + Docker 자동 흡수 + 웹 대시보드 (기본 바인딩: http://127.0.0.1:8080/)
./bin/cell-mcp -auto

# 같은 네트워크 /24 대역 스캔과 mDNS 피어링까지 사용 (공유 토큰 필요)
./bin/cell-mcp -auto -auto-lan -mdns -mesh-token "$CELL_MESH_TOKEN"

# Windows에서 WSL 내부 Docker까지 함께 스캔
./bin/cell-mcp.exe -auto -docker-host wsl://Ubuntu

# 기존 mcp.json 임포트 포함
./bin/cell-mcp -auto -import-mcp-json "$HOME/.cursor/mcp.json"
```

### 설정 파일 기반 실행

```bash
./bin/cell-mcp -config configs/cell.example.yaml -watch -transport http -addr 127.0.0.1:8080

# Claude Desktop / Cursor 등 stdio 클라이언트 연결용
./bin/cell-mcp -config configs/cell.example.yaml -watch -transport stdio
```

### 클라이언트 연결 (`mcp_config.json`)

```json
{
  "mcpServers": {
    "cell-mcp": {
      "url": "http://127.0.0.1:8080/mcp"
    }
  }
}
```

### 로컬 데모 테스트

다른 터미널에서 `mock-mcp`를 기본 스캔 포트 중 하나(`18081`)로 띄우면 3초 안에 자동 흡수됩니다.

```bash
./bin/mock-mcp -name demo-alpha -transport http -addr 127.0.0.1:18081
```

---

## 테스트

```bash
go vet ./...
go test -count=1 -v ./...
```
