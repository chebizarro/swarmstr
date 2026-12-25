nostr_dep = dependency('nostr', version: '>=2.5.2', static: true)
nostrc_chat = [dependency('nip46', version: '>=0.2.2', static: true),
               dependency('nip59', static: true), dependency('nip44', static: true),
               nostr_dep]
nip19 = meson.get_compiler('c').find_library('nip19', static: true,
  dirs: nostr_dep.get_variable(pkgconfig: 'libdir'))
chat_deps = [gio, soup, jansson, sodium, secret, nip19] + nostrc_chat
chat_sources = files('relay-chat.c', 'wire.c', 'signer.c', 'remote-signer.c')
relay_chat = static_library('metiq-relay-chat', chat_sources, dependencies: chat_deps, install: true)
install_headers('metiq-relay-chat.h', 'metiq-signer.h', subdir: 'metiq')
relay_chat_dep = declare_dependency(link_with: relay_chat, dependencies: chat_deps,
  include_directories: include_directories('.'))
import('pkgconfig').generate(relay_chat, requires: [gio, nostr_dep],
  requires_private: ['libsoup-3.0', 'jansson', 'libsodium', 'libsecret-1', 'nip44', 'nip46', 'nip59'],
  libraries_private: ['-lnip19'])

chat_fixture = executable('metiq-relay-chat-fixture', chat_sources, 'fixture.c',
  c_args: ['-DMETIQ_RELAY_FIXTURE'], dependencies: chat_deps)
signer_fixture = executable('metiq-signer-fixture', 'signer-fixture.c', dependencies: relay_chat_dep)
test('relay chat wire and Go interoperability', find_program('go'),
  args: ['test', '-race', '-count=1', '-v', './interop'], workdir: meson.current_source_dir(),
  env: ['METIQ_RELAY_CHAT_FIXTURE=' + chat_fixture.full_path(), 'METIQ_SIGNER_FIXTURE=' + signer_fixture.full_path()],
  depends: [chat_fixture, signer_fixture], timeout: 180)

message_vectors = executable('metiq-private-message-vectors', 'private-message-vectors.c',
  dependencies: relay_chat_dep)
test('shared NIP-59 and NIP-17 message vectors', message_vectors,
  args: files('../../../../docs/protocols/schema/gateway-v4/vectors/private_message.json'))

private_bus = find_program('dbus-run-session', required: false)
if private_bus.found()
  signer_service_test = executable('metiq-signer-service-test', '../../tests/signer-service.c',
    dependencies: [relay_chat_dep, client_dep])
  isolation = files('../../tests/isolated-signer.sh')
  test('NIP-55L private session bus', find_program('sh'),
    args: isolation + [private_bus.full_path(), signer_service_test, 'dbus'])
  if host_machine.system() == 'linux' and find_program('gnome-keyring-daemon', required: false).found()
    test('libsecret private session collection', find_program('sh'),
      args: isolation + [private_bus.full_path(), signer_service_test, 'vault'])
  endif
endif
