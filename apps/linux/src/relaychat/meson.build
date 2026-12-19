nostrc_chat = [dependency('nip59', static: true), dependency('nip44', static: true),
               dependency('nostr', version: '>=2.5.2', static: true)]
chat_deps = [gio, soup, jansson, sodium] + nostrc_chat
chat_sources = files('relay-chat.c', 'wire.c')
relay_chat = static_library('metiq-relay-chat', chat_sources, dependencies: chat_deps, install: true)
install_headers('metiq-relay-chat.h', subdir: 'metiq')
import('pkgconfig').generate(relay_chat, requires: [gio, nostrc_chat[2]])

chat_fixture = executable('metiq-relay-chat-fixture', chat_sources, 'fixture.c',
  c_args: ['-DMETIQ_RELAY_FIXTURE'], dependencies: chat_deps)
test('relay chat wire and Go interoperability', find_program('go'),
  args: ['test', '-race', '-count=1', '-v', './interop'], workdir: meson.current_source_dir(),
  env: ['METIQ_RELAY_CHAT_FIXTURE=' + chat_fixture.full_path()], depends: chat_fixture, timeout: 180)
