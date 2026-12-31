"""Loopback only: CONNECT, direct TLS, and a local upstream for TLS-terminating Serve."""

import asyncio
import json
import sys

HOSTS = [sys.argv[3]]
PAC = f'''function FindProxyForURL(url, host) {{
    return {json.dumps(HOSTS)}.indexOf(host) >= 0 ? 'PROXY 127.0.0.1:18443' : 'DIRECT';
}}'''.encode()


async def copy(reader, writer):
    while data := await reader.read(65536):
        writer.write(data)
        await writer.drain()


async def handle(reader, writer):
    process = None
    try:
        port = writer.get_extra_info('sockname')[1]
        if port == 18443:
            headers = await asyncio.wait_for(reader.readuntil(b'\r\n\r\n'), 5)
            request = headers.split(b'\r\n', 1)[0].split()
            if request[:2] == [b'GET', b'/proxy.pac']:
                writer.write(b'HTTP/1.1 200 OK\r\nContent-Type: application/x-ns-proxy-autoconfig\r\n'
                             b'Connection: close\r\n\r\n' + PAC)
                return
            if len(request) != 3 or request[0] != b'CONNECT' or request[1] not in {
                (host + ':443').encode() for host in HOSTS
            }:
                writer.write(b'HTTP/1.1 403 Forbidden\r\nConnection: close\r\n\r\n')
                return
            writer.write(b'HTTP/1.1 200 Connection Established\r\n\r\n')
        # Never use a client-supplied destination. The namespace has no egress.
        process = await asyncio.create_subprocess_exec(
            'docker', 'exec', '-i', sys.argv[1], 'nc', '127.0.0.1',
            '9444' if port == 18445 else '9443',
            stdin=asyncio.subprocess.PIPE, stdout=asyncio.subprocess.PIPE)
        tasks = [asyncio.create_task(copy(reader, process.stdin)),
                 asyncio.create_task(copy(process.stdout, writer))]
        try:
            await asyncio.wait(tasks, return_when=asyncio.FIRST_COMPLETED)
        finally:
            for task in tasks:
                task.cancel()
            await asyncio.gather(*tasks, return_exceptions=True)
    except (TimeoutError, ConnectionError, asyncio.IncompleteReadError, asyncio.LimitOverrunError):
        pass
    finally:
        writer.close()
        if process:
            process.stdin.close()
            await process.wait()


async def main():
    proxy = await asyncio.start_server(handle, '127.0.0.1', 18443)
    tls = await asyncio.start_server(handle, '127.0.0.1', 18444)
    upstream = await asyncio.start_server(handle, '127.0.0.1', 18445)
    async with proxy, tls, upstream:
        app = await asyncio.create_subprocess_exec('docker', 'wait', sys.argv[2])
        await app.wait()


if __name__ == '__main__':
    try:
        asyncio.run(main())
    except KeyboardInterrupt:
        pass
