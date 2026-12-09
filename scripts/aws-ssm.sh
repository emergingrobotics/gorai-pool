#!/usr/bin/env bash
# Run shell commands as root on the er-pool instance via SSM Run Command, wait
# for them, print their output and exit non-zero if they failed. No ssh needed.
#
#   scripts/aws-ssm.sh 'systemctl is-active gorai-pool' ['another command' ...]
#
# Env (the Makefile sets them from .envrc): POOL_AWS_PROFILE, POOL_AWS_REGION,
# POOL_INSTANCE_NAME (the instance's Name tag, default er-pool), SSM_TIMEOUT
# (seconds to wait, default 600).
set -euo pipefail

# The AWS key comes from the YubiKey (sops): run once under withaws so every aws
# call below shares one PIN + touch. --profile only without that key in the
# environment (with it the CLI ignores the key and asks the YubiKey again).
if [ -z "${AWS_ACCESS_KEY_ID:-}${_WITHAWS:-}" ] && command -v withaws >/dev/null; then
	_WITHAWS=1 exec withaws "$0" "$@"
fi

[ $# -gt 0 ] || { echo "usage: $0 'command' ['command' ...]" >&2; exit 2; }
NAME=${POOL_INSTANCE_NAME:-er-pool}
TIMEOUT=${SSM_TIMEOUT:-600}
profile=(--profile "${POOL_AWS_PROFILE:-herlein-main-2025}")
[ -z "${AWS_ACCESS_KEY_ID:-}" ] || profile=()
aws_() { aws "${profile[@]}" --region "${POOL_AWS_REGION:-us-west-2}" "$@"; }

iid=$(aws_ ec2 describe-instances \
	--filters "Name=tag:Name,Values=$NAME" Name=instance-state-name,Values=running \
	--query 'Reservations[].Instances[].InstanceId' --output text)
[ -n "$iid" ] && [ "$iid" != None ] || { echo "no running instance named $NAME" >&2; exit 1; }

params=$(jq -cn --args '{commands: $ARGS.positional}' "$@")
comment=$(printf '%s' "$1" | tr '\n' ' ' | cut -c1-80) # SSM: one line, <= 100 chars
cid=$(aws_ ssm send-command --instance-ids "$iid" --document-name AWS-RunShellScript \
	--comment "gorai-pool: $comment" --timeout-seconds "$TIMEOUT" \
	--parameters "$params" --query Command.CommandId --output text)

status=Pending
for _ in $(seq $((TIMEOUT / 2 + 30))); do
	status=$(aws_ ssm get-command-invocation --command-id "$cid" --instance-id "$iid" \
		--query Status --output text 2>/dev/null || echo Pending)
	case "$status" in Pending | InProgress | Delayed) sleep 2 ;; *) break ;; esac
done

aws_ ssm get-command-invocation --command-id "$cid" --instance-id "$iid" \
	--query StandardOutputContent --output text
err=$(aws_ ssm get-command-invocation --command-id "$cid" --instance-id "$iid" \
	--query StandardErrorContent --output text)
[ -z "$err" ] || printf '%s\n' "$err" >&2
[ "$status" = Success ] || { echo "$NAME ($iid): $status (SSM command $cid)" >&2; exit 1; }
