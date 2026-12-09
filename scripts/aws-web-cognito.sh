#!/usr/bin/env bash
# Set up Cognito login for the pool control web site (web/VISION.md) and hand
# its settings to er-pool. Safe to re-run.
#
#   - a "pool" group in the Emerging Robotics user pool (members may use the site)
#   - an app client "gorai-pool-web" (confidential: code flow + PKCE, client
#     secret; callback https://<host>/callback, logout https://<host>/)
#   - the users named in POOL_WEB_USERS (emails) added to the group
#   - POOL_WEB_* lines (base URL, issuer, client id and secret, group) written
#     into the robot's SSM parameter, next to its logins; make aws-install puts
#     them in /etc/gorai-pool/web.env. The secret is never printed.
#
# Env: COGNITO_PROFILE, COGNITO_REGION, COGNITO_POOL_ID, POOL_WEB_HOST,
# POOL_WEB_GROUP, POOL_WEB_USERS, POOL_AWS_PROFILE, POOL_AWS_REGION,
# POOL_ENV_PARAMETER (the Makefile sets them).
set -euo pipefail

# The AWS key comes from the YubiKey (sops): run once under withaws so every aws
# call below shares one PIN + touch. --profile only without that key in the
# environment (with it the CLI ignores the key and asks the YubiKey again).
if [ -z "${AWS_ACCESS_KEY_ID:-}${_WITHAWS:-}" ] && command -v withaws >/dev/null; then
	_WITHAWS=1 exec withaws "$0" "$@"
fi

COGNITO_PROFILE=${COGNITO_PROFILE:-herlein-main-2025}
COGNITO_REGION=${COGNITO_REGION:-us-east-1}
COGNITO_POOL_ID=${COGNITO_POOL_ID:?set COGNITO_POOL_ID (the Emerging Robotics user pool)}
POOL_WEB_HOST=${POOL_WEB_HOST:?set POOL_WEB_HOST, e.g. pool.emergingrobotics.ai}
POOL_WEB_GROUP=${POOL_WEB_GROUP:-pool}
POOL_WEB_USERS=${POOL_WEB_USERS:-}
POOL_ENV_PARAMETER=${POOL_ENV_PARAMETER:-/er/pool/gorai-pool-env}
CLIENT_NAME=gorai-pool-web

cog_profile=(--profile "$COGNITO_PROFILE")
ssm_profile=(--profile "${POOL_AWS_PROFILE:-herlein-main-2025}")
[ -z "${AWS_ACCESS_KEY_ID:-}" ] || { cog_profile=(); ssm_profile=(); }
cog() { aws "${cog_profile[@]}" --region "$COGNITO_REGION" cognito-idp "$@"; }
ssm() { aws "${ssm_profile[@]}" --region "${POOL_AWS_REGION:-us-west-2}" ssm "$@"; }

if ! cog get-group --user-pool-id "$COGNITO_POOL_ID" --group-name "$POOL_WEB_GROUP" >/dev/null 2>&1; then
	cog create-group --user-pool-id "$COGNITO_POOL_ID" --group-name "$POOL_WEB_GROUP" \
		--description "May use the pool control web site ($POOL_WEB_HOST)" >/dev/null
	echo "created group $POOL_WEB_GROUP"
fi

client_args=(
	--user-pool-id "$COGNITO_POOL_ID"
	--allowed-o-auth-flows code
	--allowed-o-auth-scopes openid email profile
	--allowed-o-auth-flows-user-pool-client
	--callback-urls "https://$POOL_WEB_HOST/callback"
	--logout-urls "https://$POOL_WEB_HOST/"
	--supported-identity-providers COGNITO
	--explicit-auth-flows ALLOW_REFRESH_TOKEN_AUTH
	--prevent-user-existence-errors ENABLED
	--access-token-validity 60 --id-token-validity 60 --refresh-token-validity 1
	--token-validity-units AccessToken=minutes,IdToken=minutes,RefreshToken=days
)
client_id=$(cog list-user-pool-clients --user-pool-id "$COGNITO_POOL_ID" --max-results 60 \
	--query "UserPoolClients[?ClientName=='$CLIENT_NAME'].ClientId | [0]" --output text)
if [ -z "$client_id" ] || [ "$client_id" = None ]; then
	client_id=$(cog create-user-pool-client --client-name "$CLIENT_NAME" --generate-secret "${client_args[@]}" \
		--query UserPoolClient.ClientId --output text)
	echo "created app client $CLIENT_NAME ($client_id)"
else
	cog update-user-pool-client --client-id "$client_id" --client-name "$CLIENT_NAME" "${client_args[@]}" >/dev/null
	echo "app client $CLIENT_NAME ($client_id) up to date"
fi
secret=$(cog describe-user-pool-client --user-pool-id "$COGNITO_POOL_ID" --client-id "$client_id" \
	--query UserPoolClient.ClientSecret --output text)
[ -n "$secret" ] && [ "$secret" != None ] || { echo "app client $client_id has no secret" >&2; exit 1; }

for email in $POOL_WEB_USERS; do
	user=$(cog list-users --user-pool-id "$COGNITO_POOL_ID" --filter "email = \"$email\"" \
		--query 'Users[0].Username' --output text)
	if [ -z "$user" ] || [ "$user" = None ]; then
		echo "no user with email $email in the user pool: invite them first" >&2
		continue
	fi
	cog admin-add-user-to-group --user-pool-id "$COGNITO_POOL_ID" --username "$user" --group-name "$POOL_WEB_GROUP"
	echo "$email is in group $POOL_WEB_GROUP"
done

# Replace the POOL_WEB_* lines of the robot's SSM parameter, keep the rest.
W=$(mktemp -d)
trap 'rm -rf "$W"' EXIT
chmod 700 "$W"
ssm get-parameter --name "$POOL_ENV_PARAMETER" --with-decryption --query Parameter.Value --output text >"$W/cur" 2>/dev/null ||
	{ echo "no SSM parameter $POOL_ENV_PARAMETER yet: make aws-env first" >&2; exit 1; }
{
	grep -v '^POOL_WEB_' "$W/cur" || true
	echo "POOL_WEB_BASE_URL=https://$POOL_WEB_HOST"
	echo "POOL_WEB_COGNITO_ISSUER=https://cognito-idp.$COGNITO_REGION.amazonaws.com/$COGNITO_POOL_ID"
	echo "POOL_WEB_COGNITO_CLIENT_ID=$client_id"
	echo "POOL_WEB_COGNITO_CLIENT_SECRET=$secret"
	echo "POOL_WEB_COGNITO_GROUP=$POOL_WEB_GROUP"
} >"$W/new"
if cmp -s "$W/cur" "$W/new"; then
	echo "SSM $POOL_ENV_PARAMETER already has the site's settings"
else
	ssm put-parameter --name "$POOL_ENV_PARAMETER" --type SecureString --overwrite \
		--value "file://$W/new" --query Version --output text >/dev/null
	echo "stored the site's settings (POOL_WEB_*) in SSM $POOL_ENV_PARAMETER (make aws-install applies them)"
fi
