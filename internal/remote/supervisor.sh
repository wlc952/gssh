# Called by bash -c with the private directory, timeout, command and stream cap.
dir=$1
limit=$2
cap=$4
set -m
SECONDS=0

# Keep a fixed prefix per stream, plus a one-byte overflow marker. Drain excess output
# so reaching a limit never changes the program's exit status via SIGPIPE.
capture() {
    head -c "$cap" >"$dir/$1" || : >"$dir/io-error"
    head -c 1 >"$dir/$1.extra" || : >"$dir/io-error"
    cat >/dev/null
}
bash -c "$3" </dev/null >"$dir/out.pipe" 2>"$dir/err.pipe" &
worker=$!
capture out <"$dir/out.pipe" &
outReader=$!
capture err <"$dir/err.pipe" &
errReader=$!
printf '%s\n' "$$" >"$dir/pid.tmp" && mv "$dir/pid.tmp" "$dir/pid"
reason=exit
while kill -0 "$worker" 2>/dev/null; do
    if [[ -f "$dir/cancel" ]]; then
        reason=cancelled
    elif (( limit > 0 && SECONDS >= limit )); then
        reason=timed_out
    fi
    if [[ $reason != exit ]]; then
        kill -KILL %1 2>/dev/null || reason=exit
        break
    fi
    sleep 0.2
done
wait "$worker"
rc=$?
# Descendants can inherit a pipe. Do not wait indefinitely for a child
# that backgrounded itself after the command exited.
for ((i=0;i<50;i++)); do
    if ! kill -0 "$outReader" 2>/dev/null && ! kill -0 "$errReader" 2>/dev/null; then break; fi
    sleep 0.05
done
for reader in "$outReader" "$errReader"; do
    if kill -0 "$reader" 2>/dev/null; then
        : >"$dir/io-error"
        kill -KILL -- "-$reader" 2>/dev/null
    fi
    wait "$reader" || : >"$dir/io-error"
done
printf '%s %d %d\n' "$reason" "$rc" "$SECONDS" >"$dir/done.tmp" && mv "$dir/done.tmp" "$dir/done"
