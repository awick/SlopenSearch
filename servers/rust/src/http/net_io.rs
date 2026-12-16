//! The TCP listener behind the HTTP server. Its streams rewrite the status
//! line of 413 answers to the reason phrase OpenSearch (Netty) sends,
//! "Request Entity Too Large", which hyper cannot be told to use.

use std::io;
use std::net::SocketAddr;
use std::pin::Pin;
use std::task::{Context, Poll};
use std::time::Duration;

use tokio::io::{AsyncRead, AsyncWrite, ReadBuf};
use tokio::net::{TcpListener, TcpStream};
use tokio::task::JoinSet;
use tokio_rustls::{server::TlsStream, TlsAcceptor};

const HYPER_413: &[u8] = b"HTTP/1.1 413 Payload Too Large\r\n";
const NETTY_413: &[u8] = b"HTTP/1.1 413 Request Entity Too Large\r\n";

pub(crate) struct OsListener(pub TcpListener);

#[derive(Clone, Copy, Debug)]
pub(crate) struct Peer {
    pub address: SocketAddr,
    pub certificates: usize,
}

impl Peer {
    fn plain(address: SocketAddr) -> Self {
        Self {
            address,
            certificates: 0,
        }
    }
}

impl axum::extract::connect_info::Connected<axum::serve::IncomingStream<'_, OsListener>> for Peer {
    fn connect_info(stream: axum::serve::IncomingStream<'_, OsListener>) -> Self {
        *stream.remote_addr()
    }
}

impl axum::serve::Listener for OsListener {
    type Io = OsStream;
    type Addr = Peer;

    async fn accept(&mut self) -> (OsStream, Peer) {
        loop {
            match self.0.accept().await {
                Ok((inner, addr)) => {
                    return (
                        OsStream {
                            inner,
                            pending: Vec::new(),
                        },
                        Peer::plain(addr),
                    )
                }
                Err(_) => tokio::task::yield_now().await,
            }
        }
    }

    fn local_addr(&self) -> io::Result<Peer> {
        self.0.local_addr().map(Peer::plain)
    }
}

type AcceptedTls = (OsStream<TlsStream<TcpStream>>, Peer);

pub(super) struct TlsListener {
    listener: TcpListener,
    acceptor: TlsAcceptor,
    pending: JoinSet<Option<AcceptedTls>>,
}

impl axum::extract::connect_info::Connected<axum::serve::IncomingStream<'_, TlsListener>> for Peer {
    fn connect_info(stream: axum::serve::IncomingStream<'_, TlsListener>) -> Self {
        *stream.remote_addr()
    }
}

impl TlsListener {
    pub(super) fn new(listener: TcpListener, acceptor: TlsAcceptor) -> Self {
        Self {
            listener,
            acceptor,
            pending: JoinSet::new(),
        }
    }
}

impl axum::serve::Listener for TlsListener {
    type Io = OsStream<TlsStream<TcpStream>>;
    type Addr = Peer;

    async fn accept(&mut self) -> AcceptedTls {
        loop {
            tokio::select! {
                completed = self.pending.join_next(), if !self.pending.is_empty() => {
                    if let Some(Ok(Some(connection))) = completed {
                        return connection;
                    }
                }
                incoming = self.listener.accept(), if self.pending.len() < 64 => {
                    match incoming {
                        Ok((stream, address)) => {
                            let acceptor = self.acceptor.clone();
                            self.pending.spawn(async move {
                                let inner = tokio::time::timeout(Duration::from_secs(10), acceptor.accept(stream))
                                    .await.ok()?.ok()?;
                                let certificates = inner.get_ref().1.peer_certificates().map_or(0, |certs| certs.len());
                                Some((OsStream { inner, pending: Vec::new() }, Peer { address, certificates }))
                            });
                        }
                        Err(_) => tokio::task::yield_now().await,
                    }
                }
            }
        }
    }

    fn local_addr(&self) -> io::Result<Peer> {
        self.listener.local_addr().map(Peer::plain)
    }
}

pub struct OsStream<S = TcpStream> {
    inner: S,
    /// Rewritten bytes already reported as written but not yet sent.
    pending: Vec<u8>,
}

impl<S: AsyncWrite + Unpin> OsStream<S> {
    fn drain(&mut self, cx: &mut Context<'_>) -> Poll<io::Result<()>> {
        while !self.pending.is_empty() {
            match Pin::new(&mut self.inner).poll_write(cx, &self.pending) {
                Poll::Ready(Ok(0)) => return Poll::Ready(Err(io::ErrorKind::WriteZero.into())),
                Poll::Ready(Ok(n)) => {
                    self.pending.drain(..n);
                }
                Poll::Ready(Err(e)) => return Poll::Ready(Err(e)),
                Poll::Pending => return Poll::Pending,
            }
        }
        Poll::Ready(Ok(()))
    }
}

impl<S: AsyncRead + Unpin> AsyncRead for OsStream<S> {
    fn poll_read(
        self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &mut ReadBuf<'_>,
    ) -> Poll<io::Result<()>> {
        Pin::new(&mut self.get_mut().inner).poll_read(cx, buf)
    }
}

impl<S: AsyncWrite + Unpin> AsyncWrite for OsStream<S> {
    fn poll_write(
        self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &[u8],
    ) -> Poll<io::Result<usize>> {
        let this = self.get_mut();
        match this.drain(cx) {
            Poll::Ready(Ok(())) => {}
            Poll::Ready(Err(e)) => return Poll::Ready(Err(e)),
            Poll::Pending => return Poll::Pending,
        }
        if let Some(pos) = buf.windows(HYPER_413.len()).position(|w| w == HYPER_413) {
            let mut out = Vec::with_capacity(buf.len() + NETTY_413.len());
            out.extend_from_slice(&buf[..pos]);
            out.extend_from_slice(NETTY_413);
            out.extend_from_slice(&buf[pos + HYPER_413.len()..]);
            this.pending = out;
            if let Poll::Ready(Err(e)) = this.drain(cx) {
                return Poll::Ready(Err(e));
            }
            return Poll::Ready(Ok(buf.len()));
        }
        Pin::new(&mut this.inner).poll_write(cx, buf)
    }

    fn poll_flush(self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<io::Result<()>> {
        let this = self.get_mut();
        match this.drain(cx) {
            Poll::Ready(Ok(())) => Pin::new(&mut this.inner).poll_flush(cx),
            other => other,
        }
    }

    fn poll_shutdown(self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<io::Result<()>> {
        let this = self.get_mut();
        match this.drain(cx) {
            Poll::Ready(Ok(())) => Pin::new(&mut this.inner).poll_shutdown(cx),
            other => other,
        }
    }
}
