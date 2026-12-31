# Configuration

This page lists every setting of plex-exporter and explains the ones that need more than a table row: who may read the metrics, a Plex server with its own certificate, and a proxy. Read it when a scrape is refused, or when your Plex server answers over https.

## Every setting

Every setting is an environment variable, read once at start. Run `docker compose up -d` again after a change.

| Variable | Description | Default |
| --- | --- | --- |
| `PLEX_URL` | Your Plex server's address with scheme and port, such as `http://192.0.2.10:32400` | required |
| `PLEX_TOKEN` | The admin token of your Plex server. Leave it out when `PLEX_TOKEN_FILE` is set | required |
| `PLEX_TOKEN_FILE` | Path to a file holding the token, such as a Docker secret. It takes precedence over `PLEX_TOKEN` and keeps the token out of `docker inspect` | _(unset)_ |
| `LISTEN_ADDR` | Address and port the metrics server listens on | `:9594` |
| `ALLOWED_HOSTS` | Comma-separated host names your scraper and health prober use in their URL, such as `plex-exporter`. An IP address and `localhost` need no entry | _(unset)_ |
| `PLEX_CA_CERT_PATH` | Absolute path inside the container to the PEM file of the CA that signed your Plex certificate, at most 1 MiB. TLS verification stays on | _(unset)_ |
| `HTTPS_PROXY` | Proxy for an `https://` `PLEX_URL`, written as an `http://` or `https://` address such as `http://proxy:3128` | _(unset)_ |
| `HTTP_PROXY` | Proxy for an `http://` `PLEX_URL`, in the same form | _(unset)_ |
| `NO_PROXY` | Comma-separated hosts, domains or IP ranges reached without the proxy, such as `plex.local,192.0.2.0/24` | _(unset)_ |

The exporter strips one trailing line ending from the token file, and refuses to start when the file holds only whitespace.

## Who may read the metrics

The port answers a request that calls it by an IP address or `localhost`, such as `http://192.0.2.20:9594/metrics`. A name in the URL, such as `plex-exporter` in `http://plex-exporter:9594/metrics`, has to be listed in `ALLOWED_HOSTS`. Any other name gets `403`. This keeps a web page in your browser from reading the metrics through a name of its own.

It is no login. Whoever reaches the port can call it by its address, so keep it on your own network.

A port after a name needs no entry of its own. An entry with a scheme, path or CIDR prefix is dropped, and the other entries still apply. The start log then shows `httpserver: dropped the ops host entries no Host can match` with the setting's name and the `positions` of the dropped entries, counted from 1, but never their text. Write each as a bare name, such as `plex-exporter` for `http://plex-exporter:9594`.

## Connecting to Plex over https

Which TLS setting you need depends on your `PLEX_URL`:

| Your `PLEX_URL` looks like | What to do |
| --- | --- |
| `http://plex:32400` or another `http://` address | Nothing, because TLS is not in use |
| `https://<hash>.plex.direct:32400`, with Plex's own certificate | Nothing, because a public CA signed it |
| `https://192.0.2.10:32400` or `https://plex.local`, with a self-signed or private CA | Mount the CA's PEM file and set `PLEX_CA_CERT_PATH` to its path |

TLS verification stays on in every case.

## Sending through a proxy

Set `HTTPS_PROXY` when `PLEX_URL` starts with `https://`, and `HTTP_PROXY` when it starts with `http://`. The lowercase `https_proxy`, `http_proxy` and `no_proxy` win over the uppercase names when both are set. A `localhost` or loopback `PLEX_URL` never goes through the proxy.

A proxy that is not an `http://` or `https://` address with a host and no path, such as a bare `proxy:3128` or a `socks5://` address, stops the exporter at start. The log names the variable whose value is refused, but never the value. When no single variable is at fault, it names every proxy variable that is set.

`NO_PROXY` is not checked. An entry the exporter cannot read is skipped, so requests to that host still go through the proxy.

## What stops the start

The container exits in each of these cases, and Docker starts it again. The log of each start has one ERROR line for every setting to repair. Of two wrong proxy settings, it names one at a time. A listen address that cannot be opened shows once the others are right.

- `PLEX_URL` is unset, is not an http or https address with a host, or holds a user name, an `@`, a `?` or a `#`. Write an `@` in its path as `%40`. The `?` and `#` in the address of Plex's own page, such as `http://192.0.2.10:32400/web/index.html#!/`, do not stop the start.
- Neither `PLEX_TOKEN` nor `PLEX_TOKEN_FILE` supplies a token, the token holds a space, or the token file cannot be read.
- The `PLEX_CA_CERT_PATH` file cannot be read, is not an absolute path, is larger than 1 MiB or holds no certificate.
- `HTTP_PROXY` or `HTTPS_PROXY` holds a malformed value.
- The listen address cannot be bound.

A bad entry in `ALLOWED_HOSTS` or `NO_PROXY` never stops it, and neither does an error from Plex. After a rejected token, a 404, a TLS failure, a timeout or a 5xx it keeps running and stays healthy. It reads the server again every 5 seconds, and `plex_http_reachable` is `0` while that read fails. After a rejected token it waits longer each time, up to 5 minutes, and goes on by itself once Plex takes the token again.
