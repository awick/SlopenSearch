use std::path::Path;
use std::sync::Arc;

use tokio_rustls::rustls::{
    pki_types::{pem::PemObject, CertificateDer, PrivateKeyDer},
    server::WebPkiClientVerifier,
    RootCertStore, ServerConfig,
};
use tokio_rustls::TlsAcceptor;

pub(crate) fn load_from_env() -> Result<Option<TlsAcceptor>, String> {
    let cert = std::env::var_os("SLOP_TLS_CERT_FILE").filter(|v| !v.is_empty());
    let key = std::env::var_os("SLOP_TLS_KEY_FILE").filter(|v| !v.is_empty());
    let client_ca = std::env::var_os("SLOP_TLS_CLIENT_CA_FILE").filter(|v| !v.is_empty());
    let (cert, key) = match (cert, key) {
        (None, None) if client_ca.is_none() => return Ok(None),
        (Some(cert), Some(key)) => (cert, key),
        _ => {
            return Err(
                "SLOP_TLS_CERT_FILE and SLOP_TLS_KEY_FILE are both required for HTTPS".into(),
            )
        }
    };

    let builder = ServerConfig::builder();
    let builder = if let Some(ca) = client_ca {
        let mut roots = RootCertStore::empty();
        for cert in read_certificates(Path::new(&ca))? {
            roots
                .add(cert)
                .map_err(|err| format!("invalid client CA: {err}"))?;
        }
        let verifier = WebPkiClientVerifier::builder(Arc::new(roots))
            .build()
            .map_err(|err| format!("invalid client CA: {err}"))?;
        builder.with_client_cert_verifier(verifier)
    } else {
        builder.with_no_client_auth()
    };
    let chain = read_certificates(Path::new(&cert))?;
    let key = PrivateKeyDer::from_pem_file(&key)
        .map_err(|err| format!("could not read TLS key: {err}"))?;
    let mut config = builder
        .with_single_cert(chain, key)
        .map_err(|err| format!("invalid TLS certificate or key: {err}"))?;
    config.alpn_protocols = vec![b"http/1.1".to_vec()];
    Ok(Some(TlsAcceptor::from(Arc::new(config))))
}

fn read_certificates(path: &Path) -> Result<Vec<CertificateDer<'static>>, String> {
    CertificateDer::pem_file_iter(path)
        .and_then(Iterator::collect)
        .map_err(|err| {
            format!(
                "could not read TLS certificates from {}: {err}",
                path.display()
            )
        })
}
