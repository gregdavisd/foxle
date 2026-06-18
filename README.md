# Foxle

![Foxle gameplay, win screen](docs/foxle_win_screen.png)

Foxle is a browser-based five-letter word puzzle game built with Go, server-rendered HTML templates, and PostgreSQL for persistence. It serves a daily puzzle mode plus session-backed play history, user accounts, and practice rounds.

## Features

- Daily word puzzle gameplay with configurable word length and attempt count
- Guest and registered user sessions
- PostgreSQL-backed stats, saved games, and session storage
- Configurable deployment under `/` or a subpath via `base_url`

## Project Layout

- `main.go`: HTTP server, routing, game logic, and database access
- `config.ini`: runtime configuration
- `schema.sql`: database schema applied at startup
- `templates/`: HTML templates
- `wordlist/words.txt`: valid puzzle words

## Requirements

- Go 1.25 or newer
- PostgreSQL
- Apache HTTP Server with `mod_proxy` and `mod_proxy_http`
- `systemd` for daemon management

## Configuration

Runtime settings are read from `config.ini`.

Relevant keys:

- `[app].port`: TCP port the Go server listens on
- `[app].base_url`: URL prefix exposed by Apache, such as `/` or `/foxle`
- `[app].secret_key`: must be at least 32 characters
- `[database].*`: PostgreSQL connection settings
- `[game].word_length`: puzzle length, default `5`
- `[game].max_attempts`: allowed guesses, default `6`

Example production adjustments:

```ini
[app]
name = Foxle
port = 8080
secret_key = replace-with-a-long-random-secret-key-value
base_url = /foxle

[database]
host = 127.0.0.1
port = 5432
user = foxle_app
password = replace-with-a-strong-password
dbname = foxle
sslmode = disable
max_idle_conns = 5
max_open_conns = 25

[game]
word_length = 5
max_attempts = 6
timezone = UTC
```

`base_url` must match the public path Apache proxies. If Apache serves the app at `https://example.com/foxle/`, set `base_url = /foxle`.

## Local Run

1. Create a PostgreSQL database and user.
2. Update `config.ini` with the correct database credentials and a strong `secret_key`.
3. Build the application:

```bash
go build -o foxle .
```

4. Run it from the repository root:

```bash
./foxle
```

The app reads `config.ini`, `schema.sql`, `templates/`, and `wordlist/` using relative paths, so the working directory must remain the project root or an equivalent deployment directory containing those files.

## PostgreSQL Setup

Example SQL:

```sql
CREATE USER foxle_app WITH PASSWORD 'replace-with-a-strong-password';
CREATE DATABASE foxle OWNER foxle_app;
GRANT ALL PRIVILEGES ON DATABASE foxle TO foxle_app;
```

The application automatically applies `schema.sql` on startup.

## systemd Deployment

The example below assumes the app is deployed to `/opt/foxle`, runs on port `8080`, and is exposed at `/foxle`.

1. Copy the binary and runtime files to the target host:

```bash
sudo mkdir -p /opt/foxle
sudo cp foxle /opt/foxle/
sudo cp config.ini schema.sql /opt/foxle/
sudo cp -r templates wordlist /opt/foxle/
```

2. Create a dedicated service account:

```bash
sudo useradd --system --home /opt/foxle --shell /usr/sbin/nologin foxle
sudo chown -R foxle:foxle /opt/foxle
```

3. Create `/etc/systemd/system/foxle.service`:

```ini
[Unit]
Description=Foxle word puzzle game
After=network.target postgresql.service
Requires=postgresql.service

[Service]
Type=simple
User=foxle
Group=foxle
WorkingDirectory=/opt/foxle
ExecStart=/opt/foxle/foxle
Restart=on-failure
RestartSec=5

[Install]
WantedBy=multi-user.target
```

4. Enable and start the service:

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now foxle
sudo systemctl status foxle
```

## Apache Reverse Proxy

Enable the required modules:

```bash
sudo a2enmod proxy proxy_http headers
sudo systemctl reload apache2
```

Configure Apache so the proxy path matches `base_url`, and the backend port matches `[app].port`.

Example virtual host for `base_url = /foxle` and `port = 8080`:

```apache
<VirtualHost *:80>
    ServerName example.com

    ProxyPreserveHost On
    RequestHeader set X-Forwarded-Proto "http"

    ProxyPass        /foxle/ http://127.0.0.1:8080/ retry=0
    ProxyPassReverse /foxle/ http://127.0.0.1:8080/
    ProxyPass        /foxle/api/ http://127.0.0.1:8080/api/ retry=0
    ProxyPassReverse /foxle/api/ http://127.0.0.1:8080/api/
    ProxyPass        /foxle/static/ http://127.0.0.1:8080/static/ retry=0
    ProxyPassReverse /foxle/static/ http://127.0.0.1:8080/static/
</VirtualHost>
```

If the app is served at the site root, set `base_url = /` and use:

```apache
ProxyPass        / http://127.0.0.1:8080/ retry=0
ProxyPassReverse / http://127.0.0.1:8080/
```

After adding the site:

```bash
sudo a2ensite foxle.conf
sudo systemctl reload apache2
```

## Operational Notes

- The service must start in a directory that contains `config.ini`, `schema.sql`, `templates/`, and `wordlist/`.
- The server exits at startup if `secret_key` is too short or the database password is unset or left at a default placeholder.
- If you change `base_url`, update both `config.ini` and the Apache proxy rules together.
