# Netstat Input Plugin

This plugin monitors network connection states. It primarily collects statistics on the distribution of various TCP/UDP connection states within the operating system, such as the number of connections in `TIME_WAIT`, `ESTABLISHED`, or `CLOSE_WAIT` states.

**Supported Platforms:** Windows, Linux, macOS, BSD, etc.

## Configuration

Linux release archives use these defaults:

```toml
disable_summary_stats = false
disable_connection_stats = true
tcp_ext = false
ip_ext = false
```

Windows release archives enable TCP/UDP connection statistics by default:

```toml
disable_summary_stats = true
disable_connection_stats = false
tcp_ext = false
ip_ext = false
```

For older Windows archives or configurations copied directly from the repository's
`conf/` directory, set `disable_connection_stats` to `false` manually. Enumerating
large numbers of connections can increase CPU usage; disable it when necessary.

`disable_summary_stats` controls Linux `/proc/net/sockstat` statistics; `tcp_ext`
and `ip_ext` are also Linux-only. Linux release defaults enable summary statistics
and disable connection statistics. Disabling connection statistics on Windows
leaves this plugin with no metrics to collect.

Run `categraf.exe --test --inputs netstat` to inspect the output after configuring it.

## Metrics

All collected metrics are prefixed with `netstat_`. Key metrics include:

- `netstat_tcp_established`: Number of TCP connections in the ESTABLISHED state
- `netstat_tcp_syn_sent`: Number of connections in the SYN_SENT state
- `netstat_tcp_syn_recv`: Number of connections in the SYN_RECV state
- `netstat_tcp_fin_wait1`: Number of connections in the FIN_WAIT1 state
- `netstat_tcp_fin_wait2`: Number of connections in the FIN_WAIT2 state
- `netstat_tcp_time_wait`: Number of connections in the TIME_WAIT state (high values may indicate port exhaustion)
- `netstat_tcp_close`: Number of connections in the CLOSE state
- `netstat_tcp_close_wait`: Number of connections in the CLOSE_WAIT state (high values may indicate an unresponsive application failing to release connections)
- `netstat_tcp_last_ack`: Number of connections in the LAST_ACK state
- `netstat_tcp_listen`: Number of sockets in the LISTEN state
- `netstat_tcp_closing`: Number of connections in the CLOSING state
- `netstat_tcp_none`: Number of TCP connections with an unknown state
- `netstat_udp_socket`: Number of active UDP sockets

## Dashboards

These metrics are essential for basic server monitoring. Typically, OS network connection monitoring is unified under a global **System** dashboard alongside CPU and disk metrics.
For standalone viewing, a basic Dashboard focusing solely on TCP/UDP connection states is also provided in this directory.
