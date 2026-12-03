#!/bin/sh
# Install or upgrade Berth on this server.
#
#   curl -fsSL https://github.com/Onyekachukwu-Nweke/berth/releases/latest/download/install.sh \
#     | sudo sh -s -- --domain deploy.example.com --email ops@example.com
#
# Re-running it upgrades Berth. Secrets already in the .env are never
# replaced, so a re-run can't lock you out of your data.
set -eu

# Stamped by the release workflow; a copy straight from the repo installs the
# latest release.
BERTH_RELEASE="__BERTH_VERSION__"
REPO="Onyekachukwu-Nweke/berth"

DIR=/opt/berth
DOMAIN=""
EMAIL=""
DATABASE_URL_ARG=""
ADMINS=""
VERSION=""
APP_ID=""
APP_SLUG=""
CLIENT_ID=""
CLIENT_SECRET=""
APP_KEY_FILE=""
IMAGE_PREFIX=""
COMPOSE_FILE_ARG=""
INSTALL_DOCKER=1
PULL=1

usage() {
	cat <<'EOF'
Usage: install.sh [options]

  --domain NAME             Serve Berth on https://NAME (Caddy gets the certificate).
                            Point the domain's DNS at this server first.
  --email ADDRESS           Email for Let's Encrypt expiry notices (optional).
  --database-url URL        Use your own Postgres instead of the bundled one.
                            Prefer sslmode=require for a database on another host.
  --admins LOGINS           Comma-separated GitHub logins with full control.
  --version VERSION         Release to install, e.g. v1.0.0 (default: this script's).
  --dir PATH                Where Berth lives (default: /opt/berth).

  GitHub App (asked for when missing; see the README for the App's settings):
  --github-app-id ID
  --github-app-slug SLUG
  --github-client-id ID
  --github-client-secret SECRET
  --github-app-key FILE     The App's private key (.pem).

  --no-docker-install       Fail instead of installing Docker when it's missing.
  -h, --help
EOF
}

say() { printf '==> %s\n' "$*"; }
warn() { printf 'warning: %s\n' "$*" >&2; }
die() { printf 'error: %s\n' "$*" >&2; exit 1; }

while [ $# -gt 0 ]; do
	case "$1" in
	--domain) DOMAIN="${2:?--domain needs a value}"; shift 2 ;;
	--email) EMAIL="${2:?--email needs a value}"; shift 2 ;;
	--database-url) DATABASE_URL_ARG="${2:?--database-url needs a value}"; shift 2 ;;
	--admins) ADMINS="${2:?--admins needs a value}"; shift 2 ;;
	--version) VERSION="${2:?--version needs a value}"; shift 2 ;;
	--dir) DIR="${2:?--dir needs a value}"; shift 2 ;;
	--github-app-id) APP_ID="${2:?}"; shift 2 ;;
	--github-app-slug) APP_SLUG="${2:?}"; shift 2 ;;
	--github-client-id) CLIENT_ID="${2:?}"; shift 2 ;;
	--github-client-secret) CLIENT_SECRET="${2:?}"; shift 2 ;;
	--github-app-key) APP_KEY_FILE="${2:?}"; shift 2 ;;
	# For testing a build before it's released.
	--image-prefix) IMAGE_PREFIX="${2:?}"; shift 2 ;;
	--compose-file) COMPOSE_FILE_ARG="${2:?}"; shift 2 ;;
	--no-pull) PULL=0; shift ;;
	--no-docker-install) INSTALL_DOCKER=0; shift ;;
	-h | --help) usage; exit 0 ;;
	*) usage >&2; die "unknown option: $1" ;;
	esac
done

case "$DOMAIN" in
*/* | *:*) die "--domain takes a bare host name like deploy.example.com, not a URL" ;;
esac

if [ -z "$VERSION" ]; then
	case "$BERTH_RELEASE" in
	__*) VERSION=latest ;;
	*) VERSION="$BERTH_RELEASE" ;;
	esac
fi

# --- prerequisites ----------------------------------------------------------

if [ "$(id -u)" -ne 0 ]; then
	warn "not running as root: this works only if you can already use Docker and write to $DIR"
fi

if ! command -v docker >/dev/null 2>&1; then
	[ "$INSTALL_DOCKER" -eq 1 ] || die "Docker is not installed"
	[ "$(id -u)" -eq 0 ] || die "Docker is not installed; re-run as root to install it"
	say "installing Docker (get.docker.com)"
	command -v curl >/dev/null 2>&1 || die "curl is required"
	curl -fsSL https://get.docker.com | sh
fi
docker compose version >/dev/null 2>&1 || die "the Docker Compose plugin is missing (docker compose)"
docker info >/dev/null 2>&1 || die "can't talk to Docker; is it running, and may this user use it?"

# --- answers ----------------------------------------------------------------

# Read prompts from the terminal: under `curl | sh` stdin is the script.
TTY=""
if [ -r /dev/tty ] && [ -w /dev/tty ]; then TTY=/dev/tty; fi

ask() { # ask VAR "Question" [secret]
	[ -n "$TTY" ] || die "missing $1; pass it as an option (see --help)"
	printf '%s: ' "$2" >"$TTY"
	if [ "${3:-}" = secret ]; then
		stty -echo <"$TTY" 2>/dev/null || true
		IFS= read -r _answer <"$TTY" || true
		stty echo <"$TTY" 2>/dev/null || true
		printf '\n' >"$TTY"
	else
		IFS= read -r _answer <"$TTY" || true
	fi
	[ -n "$_answer" ] || die "$1 is required"
	eval "$1=\$_answer"
}

mkdir -p "$DIR"
chmod 700 "$DIR"
ENV_FILE="$DIR/.env"
umask 077
[ -f "$ENV_FILE" ] || : >"$ENV_FILE"
chmod 600 "$ENV_FILE"

# Values in .env are written unquoted; nothing Berth stores has spaces.
get() { sed -n "s/^$1=//p" "$ENV_FILE" | tail -n 1 | sed "s/^[\"']//; s/[\"']\$//"; }
put() { # put KEY VALUE: replace or append
	_tmp="$ENV_FILE.tmp"
	grep -v "^$1=" "$ENV_FILE" >"$_tmp" || true
	printf '%s=%s\n' "$1" "$2" >>"$_tmp"
	mv "$_tmp" "$ENV_FILE"
}
keep() { [ -n "$(get "$1")" ] || put "$1" "$2"; } # set only when missing

rand_b64() { head -c 32 /dev/urandom | base64 | tr -d '\n'; }
rand_hex() { head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n'; }

# Secrets: generated once, never replaced.
keep BERTH_MASTER_KEY "$(rand_b64)"
keep POSTGRES_PASSWORD "$(rand_hex)"

# Database.
if [ -n "$DATABASE_URL_ARG" ]; then
	put DATABASE_URL "$DATABASE_URL_ARG"
	put BERTH_BUNDLED_DB 0
elif [ -z "$(get DATABASE_URL)" ]; then
	put DATABASE_URL "postgres://berth:$(get POSTGRES_PASSWORD)@postgres:5432/berth?sslmode=disable"
	put BERTH_BUNDLED_DB 1
fi
[ -n "$(get BERTH_BUNDLED_DB)" ] || put BERTH_BUNDLED_DB 1

# Admins and the GitHub App.
[ -n "$ADMINS" ] && put BERTH_ADMINS "$ADMINS"
[ -n "$(get BERTH_ADMINS)" ] || { ask ADMINS "GitHub logins of Berth's admins (comma-separated)"; put BERTH_ADMINS "$ADMINS"; }

[ -n "$APP_ID" ] && put GITHUB_APP_ID "$APP_ID"
[ -n "$APP_SLUG" ] && put GITHUB_APP_SLUG "$APP_SLUG"
[ -n "$CLIENT_ID" ] && put GITHUB_CLIENT_ID "$CLIENT_ID"
[ -n "$CLIENT_SECRET" ] && put GITHUB_CLIENT_SECRET "$CLIENT_SECRET"
if [ -n "$APP_KEY_FILE" ]; then
	[ -r "$APP_KEY_FILE" ] || die "can't read $APP_KEY_FILE"
	put GITHUB_APP_PRIVATE_KEY "$(base64 <"$APP_KEY_FILE" | tr -d '\n')"
fi
if [ -z "$(get GITHUB_APP_ID)" ]; then
	say "Berth signs people in through a GitHub App. Create one first (README: \"GitHub App\")."
	ask APP_ID "GitHub App ID"; put GITHUB_APP_ID "$APP_ID"
fi
[ -n "$(get GITHUB_APP_SLUG)" ] || { ask APP_SLUG "GitHub App slug (from its URL)"; put GITHUB_APP_SLUG "$APP_SLUG"; }
[ -n "$(get GITHUB_CLIENT_ID)" ] || { ask CLIENT_ID "GitHub App client ID"; put GITHUB_CLIENT_ID "$CLIENT_ID"; }
[ -n "$(get GITHUB_CLIENT_SECRET)" ] || { ask CLIENT_SECRET "GitHub App client secret" secret; put GITHUB_CLIENT_SECRET "$CLIENT_SECRET"; }
if [ -z "$(get GITHUB_APP_PRIVATE_KEY)" ]; then
	ask APP_KEY_FILE "Path to the GitHub App private key (.pem) on this server"
	[ -r "$APP_KEY_FILE" ] || die "can't read $APP_KEY_FILE"
	put GITHUB_APP_PRIVATE_KEY "$(base64 <"$APP_KEY_FILE" | tr -d '\n')"
fi

# Domain and HTTPS. A domain given now replaces an earlier one.
[ -n "$DOMAIN" ] && put BERTH_DOMAIN "$DOMAIN"
[ -n "$EMAIL" ] && put BERTH_ACME_EMAIL "$EMAIL"
DOMAIN="$(get BERTH_DOMAIN)"
EMAIL="$(get BERTH_ACME_EMAIL)"
if [ -n "$DOMAIN" ]; then
	put BERTH_PUBLIC_URL "https://$DOMAIN"
	put BERTH_WEB_BIND 127.0.0.1
	{
		if [ -n "$EMAIL" ]; then printf '{\n\temail %s\n}\n\n' "$EMAIL"; fi
		printf '%s {\n\tencode zstd gzip\n\treverse_proxy web:4321\n}\n' "$DOMAIN"
	} >"$DIR/Caddyfile"
	chmod 644 "$DIR/Caddyfile"
else
	IP="$(hostname -I 2>/dev/null | awk '{print $1}')"
	keep BERTH_PUBLIC_URL "http://${IP:-localhost}:$(get BERTH_WEB_PORT | grep . || echo 4321)"
	put BERTH_WEB_BIND 0.0.0.0
fi

profiles=""
[ "$(get BERTH_BUNDLED_DB)" = 1 ] && profiles="postgres"
[ -n "$DOMAIN" ] && profiles="${profiles:+$profiles,}caddy"
put COMPOSE_PROFILES "$profiles"
put BERTH_VERSION "$VERSION"
[ -n "$IMAGE_PREFIX" ] && put BERTH_IMAGE_PREFIX "$IMAGE_PREFIX"

# --- compose file -----------------------------------------------------------

if [ -n "$COMPOSE_FILE_ARG" ]; then
	cp "$COMPOSE_FILE_ARG" "$DIR/docker-compose.yml"
else
	if [ "$VERSION" = latest ]; then
		url="https://github.com/$REPO/releases/latest/download/docker-compose.yml"
	else
		url="https://github.com/$REPO/releases/download/$VERSION/docker-compose.yml"
	fi
	say "downloading $url"
	curl -fsSL "$url" -o "$DIR/docker-compose.yml.new" || die "couldn't download the compose file for $VERSION"
	mv "$DIR/docker-compose.yml.new" "$DIR/docker-compose.yml"
fi
chmod 644 "$DIR/docker-compose.yml"

# --- backups ----------------------------------------------------------------

cat >"$DIR/backup.sh" <<'EOF'
#!/bin/sh
# Nightly dump of Berth's bundled database; keeps 14 days. The dumps are
# useless without BERTH_MASTER_KEY from .env, so store that key elsewhere too.
set -eu
cd "$(dirname "$0")"
mkdir -p backups
f="backups/berth-$(date +%Y%m%d-%H%M%S).sql.gz"
env -i PATH="$PATH" HOME="${HOME:-/root}" docker compose exec -T postgres pg_dump -U berth berth | gzip >"$f.tmp"
mv "$f.tmp" "$f"
find backups -name 'berth-*.sql.gz' -mtime +14 -delete
EOF
chmod 700 "$DIR/backup.sh"
if [ "$(get BERTH_BUNDLED_DB)" = 1 ] && [ "$(id -u)" -eq 0 ] && [ -d /etc/cron.d ]; then
	printf '15 3 * * * root %s/backup.sh >>%s/backups.log 2>&1\n' "$DIR" "$DIR" >/etc/cron.d/berth-backup
	chmod 644 /etc/cron.d/berth-backup
fi

# --- start ------------------------------------------------------------------

cd "$DIR"
# Compose prefers variables from the calling shell over .env, so an exported
# DATABASE_URL (say) would silently win. Run it with a clean environment:
# .env is the only source of Berth's settings.
compose() { env -i PATH="$PATH" HOME="${HOME:-/root}" ${DOCKER_HOST:+DOCKER_HOST="$DOCKER_HOST"} docker compose "$@"; }
if [ "$PULL" -eq 1 ]; then
	say "pulling Berth $VERSION"
	compose pull --quiet
fi
say "starting"
compose up -d --remove-orphans

port="$(get BERTH_WEB_PORT)"
port="${port:-4321}"
i=0
# Up means: the API answers /healthz (it only listens once its database is
# reachable and migrated) and the web app serves the login page.
up() {
	compose exec -T web wget -q -O /dev/null http://api:7778/healthz 2>/dev/null &&
		curl -fsS -o /dev/null "http://127.0.0.1:$port/login" 2>/dev/null
}
until up; do
	i=$((i + 1))
	if [ "$i" -gt 60 ]; then
		compose ps
		compose logs --tail 20 api >&2 || true
		die "Berth didn't answer within 2 minutes; see: cd $DIR && docker compose logs api web"
	fi
	sleep 2
done

say "Berth $VERSION is running"
printf '\n  Open:      %s\n' "$(get BERTH_PUBLIC_URL)"
printf '  Callback:  %s/api/auth/callback   (set this on your GitHub App)\n' "$(get BERTH_PUBLIC_URL)"
if [ -n "$DOMAIN" ]; then
	printf '  DNS:       %s must point at this server; Caddy retries the certificate until it does.\n' "$DOMAIN"
fi
printf '  Config:    %s/.env (root only)\n' "$DIR"
printf '\n  Back up BERTH_MASTER_KEY from %s/.env somewhere off this server.\n' "$DIR"
printf '  Without it, Berth (and its backups) can'\''t read your servers'\'' SSH keys.\n\n'
