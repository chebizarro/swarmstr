"""Materialize only the expected owner fields in a private runner directory."""
import base64
import json
import os
from pathlib import Path
import sys

secret, directory = sys.argv[1:]
fields = {
    'METIQ_MAC_SIGN_CREDENTIALS': {'pkcs12_base64': 'certificate.p12', 'password': 'password'},
    'METIQ_MAC_NOTARY_CREDENTIALS': {'api_key_pem': 'AuthKey.p8', 'key_id': 'key-id', 'issuer_id': 'issuer'},
    'METIQ_WINDOWS_SIGN_CREDENTIALS': {'pkcs12_base64': 'certificate.p12', 'password': 'password'},
}[secret]
try:
    credentials = json.loads(os.environ[secret])
    if credentials.keys() != fields.keys():
        raise ValueError()
    for field, name in fields.items():
        value = credentials[field]
        if not isinstance(value, str) or not value or '\x00' in value:
            raise ValueError()
        if field == 'pkcs12_base64':
            value = base64.b64decode(value, validate=True)
        else:
            value = value.encode()
        (Path(directory) / name).write_bytes(value)
except (ValueError, KeyError, TypeError, AttributeError):
    # Never echo malformed secret material.
    sys.exit('Missing or invalid credential fields for ' + secret)
