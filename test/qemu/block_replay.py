"""Serve one disposable QEMU NBD disk and record its ordered write/flush trace.

The live view contains all writes. A power cut keeps exactly the prefix ending
at the last observed flush, discarding the rest. No FUA, trim, write-zeroes,
resize or multi-connection support is advertised. Unexpected commands fail
the test rather than silently changing the crash model.
"""

import socket
import struct
import threading


def recv(sock, size):
    data = bytearray()
    while len(data) < size:
        more = sock.recv(size - len(data))
        if not more:
            raise EOFError('QEMU disconnected')
        data.extend(more)
    return data


class BlockReplay:
    def __init__(self, path, baseline):
        self.baseline = baseline
        self.live = bytearray(baseline)
        self.events = []  # (offset, bytes) for writes, None for flushes
        self.error = None
        self.conn = None
        self.stop = threading.Event()
        self.conn_lock = threading.Lock()
        self.listener = socket.socket(socket.AF_UNIX)
        self.listener.bind(str(path))
        self.listener.listen(1)
        self.listener.settimeout(0.2)
        self.thread = threading.Thread(target=self.serve, daemon=True)

    def __enter__(self):
        self.thread.start()
        return self

    def __exit__(self, *_):
        self.stop.set()
        with self.conn_lock:
            if self.conn is not None:
                try:
                    self.conn.shutdown(socket.SHUT_RDWR)
                except OSError:
                    pass  # The connection may have closed with QEMU already.
        self.thread.join()
        self.listener.close()
        if self.error:
            raise RuntimeError('NBD trace failed') from self.error

    def serve(self):
        try:
            while not self.stop.is_set():
                try:
                    conn, _ = self.listener.accept()
                except socket.timeout:
                    continue
                with conn:
                    with self.conn_lock:
                        if self.stop.is_set():
                            return
                        self.conn = conn
                    self.session(conn)
                return
        except EOFError:
            # The host stops QEMU only after collecting the final marker. A
            # premature disconnect instead fails the serial marker check.
            pass
        except OSError as exc:
            if not self.stop.is_set():
                self.error = exc
        except Exception as exc:
            self.error = exc

    def session(self, conn):
        options_magic = 0x49484156454F5054
        conn.sendall(struct.pack('>QQH', 0x4E42444D41474943, options_magic, 3))
        flags, = struct.unpack('>I', recv(conn, 4))
        if flags & ~3 or not flags & 1:
            raise ValueError(f'unsupported client flags {flags:#x}')
        while True:
            magic, option, length = struct.unpack('>QII', recv(conn, 16))
            if magic != options_magic or length > 4096:
                raise ValueError(f'invalid NBD option {magic:#x}, {length}')
            recv(conn, length)
            if option == 1:  # NBD_OPT_EXPORT_NAME
                conn.sendall(struct.pack('>QH', len(self.live), 1 | 4))  # HAS_FLAGS | SEND_FLUSH
                if not flags & 2:
                    conn.sendall(bytes(124))
                break
            # Unimplemented optional negotiation (including GO); QEMU falls
            # back to EXPORT_NAME. Always describe capabilities truthfully.
            conn.sendall(struct.pack('>QIII', 0x3E889045565A9, option, 0x80000001, 0))

        while True:
            magic, flags, cmd, cookie, offset, length = struct.unpack('>IHHQQI', recv(conn, 28))
            if magic != 0x25609513 or flags or offset + length > len(self.live) or length > 16 << 20:
                raise ValueError(f'invalid request {magic:#x}, {flags}, {offset}, {length}')
            data = b''
            if cmd == 0:
                data = self.live[offset:offset + length]
            elif cmd == 1:
                data_in = recv(conn, length)
                self.live[offset:offset + length] = data_in
                self.events.append((offset, data_in))
            elif cmd == 2:
                return
            elif cmd == 3:
                self.events.append(None)
            else:
                raise ValueError(f'unexpected NBD command {cmd}')
            conn.sendall(struct.pack('>IIQ', 0x67446698, 0, cookie) + data)

    def materialize(self, path, events, flushed_only=True):
        last_flush = max((i + 1 for i, event in enumerate(events) if event is None), default=0)
        prefix = events[:last_flush] if flushed_only else events
        with path.open('wb') as f:
            f.write(self.baseline)
            for event in prefix:
                if event is not None:
                    offset, data = event
                    f.seek(offset)
                    f.write(data)
        return last_flush
