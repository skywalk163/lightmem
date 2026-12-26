#!/bin/sh
# lightmem 生产只读基线探针（T-1344）
#
# 用途：作为 `scripts/lightmem_bluegreen_soak.py --prod-probe-cmd` 的 before/after
# 比对基线（例如：--prod-probe-cmd "sh scripts/lightmem_prod_probe.sh"）。
#
# 约束（只读）：
#   * 不写任何文件、不启停/不重载任何服务、不发任何写请求；
#   * 只读文件（二进制哈希、pidfile、配置里的 PG 口令）+ 只读 HTTP GET /healthz
#     + 只读 SQL（SELECT count/group by）；输出 `key=value` 行，确定性排序，前后可比。
#
# 口径（T-1325 教训）：
#   * procs 只收可执行路径以 "$LIGHTMEM_PROD_PREFIX/" 开头的过程——soak 自身的临时
#     gateway（临时 work-dir 下的 lightmem-gateway）与其它用户的 /tmp、/home eval
#     进程都不在集合内；
#   * ports 只收上述“生产 PID 集合”持有的监听端口，并排除 loopback（127.0.0.0/8、
#     ::1、localhost）——soak 临时 gateway 只绑 127.0.0.1:ephemeral，双重排除；
#   * sha256 依次尝试绝对路径 sha256sum（/sbin、/usr/bin…）→ PATH 里的 sha256sum
#     → /usr/bin/shasum → python3 hashlib，受限 PATH（如 /usr/local/bin:/usr/bin:/bin）
#     下也不会像 T-1325 那样输出空哈希。
#
# 可覆盖环境变量（默认值即 0.88 生产口径）：
#   LIGHTMEM_PROD_PREFIX      默认 /usr/local/lightmem
#   LIGHTMEM_RUN_DIR          默认 /var/run/lightmem（lightmem.pid / lightmem-mcp.pid）
#   LIGHTMEM_HEALTH_PORT      默认 18443（kernel）
#   LIGHTMEM_MCP_HEALTH_PORT  默认 18444（mcp）
#   LIGHTMEM_PG_ENV_FILE      默认 /var/db/lightmem/pg_app.env（只读取 LIMS_PG_PASSWORD）
#   LIGHTMEM_PG_HOST/PORT/USER/DB  默认 10.0.10.10/5432/lightmem_app/lims_dsh
#
# 退出码：0 = 探针完成且找到 ≥1 个生产进程；1 = 未找到生产进程（基线无效，fail-closed）。
set -u

PREFIX=${LIGHTMEM_PROD_PREFIX:-/usr/local/lightmem}
RUN_DIR=${LIGHTMEM_RUN_DIR:-/var/run/lightmem}
HEALTH_PORT=${LIGHTMEM_HEALTH_PORT:-18443}
MCP_HEALTH_PORT=${LIGHTMEM_MCP_HEALTH_PORT:-18444}
PG_ENV_FILE=${LIGHTMEM_PG_ENV_FILE:-/var/db/lightmem/pg_app.env}
PG_HOST=${LIGHTMEM_PG_HOST:-10.0.10.10}
PG_PORT=${LIGHTMEM_PG_PORT:-5432}
PG_USER=${LIGHTMEM_PG_USER:-lightmem_app}
PG_DB=${LIGHTMEM_PG_DB:-lims_dsh}
KERNEL_BIN="$PREFIX/lightmem-kernel"
MCP_BIN="$PREFIX/lightmem-mcp"

find_python() {
    for p in /usr/local/bin/python3.12 /usr/local/bin/python3 /usr/bin/python3 /bin/python3; do
        if [ -x "$p" ]; then
            printf '%s\n' "$p"
            return 0
        fi
    done
    command -v python3 2>/dev/null || true
}
PY=$(find_python)

CURL=""
for c in /usr/local/bin/curl /usr/bin/curl /bin/curl; do
    if [ -x "$c" ]; then CURL=$c; break; fi
done
if [ -z "$CURL" ]; then CURL=$(command -v curl 2>/dev/null || true); fi

sha256_file() {
    f=$1
    if [ ! -r "$f" ]; then
        printf '%s\n' "missing"
        return 0
    fi
    h=""
    for s in /sbin/sha256sum /usr/bin/sha256sum /bin/sha256sum /usr/local/bin/sha256sum; do
        if [ -x "$s" ]; then
            h=$("$s" "$f" 2>/dev/null | awk '{print $1}')
            if [ -n "$h" ]; then printf '%s\n' "$h"; return 0; fi
        fi
    done
    s=$(command -v sha256sum 2>/dev/null || true)
    if [ -n "$s" ]; then
        h=$("$s" "$f" 2>/dev/null | awk '{print $1}')
        if [ -n "$h" ]; then printf '%s\n' "$h"; return 0; fi
    fi
    if [ -x /usr/bin/shasum ]; then
        h=$(/usr/bin/shasum -a 256 "$f" 2>/dev/null | awk '{print $1}')
        if [ -n "$h" ]; then printf '%s\n' "$h"; return 0; fi
    fi
    if [ -n "$PY" ]; then
        h=$("$PY" -c 'import hashlib,sys; print(hashlib.sha256(open(sys.argv[1],"rb").read()).hexdigest())' "$f" 2>/dev/null) || h=""
        if [ -n "$h" ]; then printf '%s\n' "$h"; return 0; fi
    fi
    printf '%s\n' "unavailable"
}

read_pid() {
    f=$1
    if [ -r "$f" ]; then
        v=$(sed -n '1{s/[^0-9]//g;p;}' "$f" 2>/dev/null)
        if [ -n "$v" ]; then printf '%s\n' "$v"; return 0; fi
    fi
    printf '%s\n' "missing"
}

# 生产进程集合（可执行路径前缀 $PREFIX/）与对应 PID 列表（供端口过滤用）。
PS_OUT=$(ps axww -o user -o pid -o args 2>/dev/null || true)
PROCS=$(printf '%s\n' "$PS_OUT" | awk -v pfx="$PREFIX/" '
    NR == 1 { next }
    {
        cmd = $3
        if (cmd != "" && index(cmd, pfx) == 1) {
            printf "%s:%s:%s\n", $1, $2, cmd
        }
    }' | sort | tr '\n' ';')
PROD_PIDS=$(printf '%s\n' "$PS_OUT" | awk -v pfx="$PREFIX/" '
    NR == 1 { next }
    {
        if ($3 != "" && index($3, pfx) == 1) printf " %s ", $2
    }')

# 生产端口：只收生产 PID 持有的监听端口，排除 loopback 临时端口。
PORTS="unavailable"
SOCKSTAT=$(command -v sockstat 2>/dev/null || true)
if [ -z "$SOCKSTAT" ]; then
    for c in /usr/bin/sockstat /usr/sbin/sockstat /bin/sockstat; do
        if [ -x "$c" ]; then SOCKSTAT=$c; break; fi
    done
fi
if [ -n "$SOCKSTAT" ] && [ -n "$PROD_PIDS" ]; then
    PORTS=$("$SOCKSTAT" -46 -lP tcp 2>/dev/null | awk -v pids="$PROD_PIDS" '
        {
            pid = $3; cmd = $2; addr = $6
            if (pid == "" || index(pids, " " pid " ") == 0) next
            if (addr ~ /^127\./ || addr ~ /^\[::1\]/ || addr ~ /^::1/ || addr ~ /^localhost:/) next
            printf "%s %s\n", cmd, addr
        }' | sort | tr '\n' ';')
fi
if [ "$PORTS" = "unavailable" ] && command -v ss >/dev/null 2>&1 && [ -n "$PROD_PIDS" ]; then
    # Linux 回退：ss -ltnpH（生产目标机是 FreeBSD sockstat，这里只为可移植）。
    PORTS=$(ss -ltnpH 2>/dev/null | awk -v pids="$PROD_PIDS" '
        {
            addr = $4; pid = ""; cmd = "lightmem"
            if (match($0, /pid=[0-9]+/)) pid = substr($0, RSTART + 4, RLENGTH - 4)
            if (match($0, /\("[^"]+"/)) cmd = substr($0, RSTART + 2, RLENGTH - 3)
            if (pid == "" || index(pids, " " pid " ") == 0) next
            if (addr ~ /^127\./ || addr ~ /^\[::1\]/ || addr ~ /^::1/ || addr ~ /^localhost:/) next
            printf "%s %s\n", cmd, addr
        }' | sort | tr '\n' ';')
fi

probe_health() {
    port=$1
    shift
    if [ -z "$CURL" ]; then printf '%s\n' "unavailable"; return 0; fi
    raw=$("$CURL" -fsS -m 5 "http://127.0.0.1:$port/healthz" 2>/dev/null) || { printf '%s\n' "unavailable"; return 0; }
    if [ -n "$PY" ]; then
        out=$(printf '%s' "$raw" | "$PY" -c '
import json, sys
keys = sys.argv[1:]
try:
    d = json.load(sys.stdin)
except Exception:
    sys.exit(1)
print(" ".join("%s=%s" % (k, d.get(k)) for k in keys))' "$@" 2>/dev/null) || out=""
        if [ -n "$out" ]; then printf '%s\n' "$out"; return 0; fi
    fi
    printf '%s\n' "unavailable"
}

HEALTHZ=$(probe_health "$HEALTH_PORT" status version backend profile started_at)
MCP_HEALTHZ=$(probe_health "$MCP_HEALTH_PORT" service status upstream_status version)

# 生产行数（只读 SELECT）：口令只从 env 文件读入 PGPASSWORD，不回显、不落盘。
ROWS_TOTAL="unavailable"
ROWS_BY_KIND="unavailable"
PSQL=""
for c in /usr/local/bin/psql /usr/bin/psql /bin/psql; do
    if [ -x "$c" ]; then PSQL=$c; break; fi
done
if [ -z "$PSQL" ]; then PSQL=$(command -v psql 2>/dev/null || true); fi
if [ -r "$PG_ENV_FILE" ] && [ -n "$PSQL" ]; then
    PW=$(sed -n 's/^LIMS_PG_PASSWORD=//p' "$PG_ENV_FILE" 2>/dev/null | sed -n '1{s/^"//; s/"$//; p;}')
    if [ -n "$PW" ]; then
        RT=$(PGCONNECT_TIMEOUT=5 PGPASSWORD="$PW" "$PSQL" -X -q -A -t -w \
            -h "$PG_HOST" -p "$PG_PORT" -U "$PG_USER" -d "$PG_DB" \
            -c "select count(*) from memories" 2>/dev/null | tr -d '[:space:]') || RT=""
        if [ -n "$RT" ]; then ROWS_TOTAL=$RT; fi
        RK=$(PGCONNECT_TIMEOUT=5 PGPASSWORD="$PW" "$PSQL" -X -q -A -t -w \
            -h "$PG_HOST" -p "$PG_PORT" -U "$PG_USER" -d "$PG_DB" \
            -c "select memory_kind||'='||count(*) from memories group by memory_kind order by memory_kind" 2>/dev/null | tr '\n' ',') || RK=""
        if [ -n "$RK" ]; then ROWS_BY_KIND=$RK; fi
    fi
fi

EXIT=0
if [ -z "$PROCS" ]; then
    echo "probe_error=no production process with executable prefix $PREFIX/" >&2
    EXIT=1
fi

echo "kernel_sha256=$(sha256_file "$KERNEL_BIN")"
echo "mcp_sha256=$(sha256_file "$MCP_BIN")"
echo "pidfile_kernel_pid=$(read_pid "$RUN_DIR/lightmem.pid")"
echo "pidfile_mcp_pid=$(read_pid "$RUN_DIR/lightmem-mcp.pid")"
echo "procs=$PROCS"
echo "ports=$PORTS"
echo "healthz=$HEALTHZ"
echo "mcp_healthz=$MCP_HEALTHZ"
echo "rows_total=$ROWS_TOTAL"
echo "rows_by_kind=$ROWS_BY_KIND"
exit "$EXIT"