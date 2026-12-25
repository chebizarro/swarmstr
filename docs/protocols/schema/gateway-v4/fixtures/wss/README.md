# Loopback WSS test credentials

`certificates.sh` uses OpenSSL to generate a short-lived test CA and leaf in
private scratch storage. The leaf has only the `127.0.0.1` IP subject
alternative name, so the same peer can exercise both a match and a hostname
mismatch. The signing key is discarded immediately; the tests remove the
remaining fixture files when finished.

Do not install the fixture CA in any user or machine trust store. The native
tests supply it only to an isolated test trust evaluation. Their untrusted
case uses the default backend. `peer.py` binds only to `127.0.0.1` and prints
the OS-assigned port once it is listening. It is not a gateway implementation.
