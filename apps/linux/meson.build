project('metiq-client', 'c', version: '0.1.0', default_options: ['c_std=c11', 'warning_level=2'])
gio = dependency('gio-2.0', version: '>=2.76')
soup = dependency('libsoup-3.0', version: '>=3.4')
jansson = dependency('jansson', version: '>=2.14')
sodium = dependency('libsodium')
secret = dependency('libsecret-1')
contract = '../../docs/protocols/schema/gateway-v4'
schema = custom_target('embedded gateway schema',
  input: contract / 'gateway.schema.json',
  output: 'gateway-schema.inc',
  command: [find_program('python3'), files('embed-schema.py'), '@INPUT@', '@OUTPUT@'])
client_inc = include_directories('src/client')
client = library('metiq-client', schema,
  'src/client/client.c', 'src/client/codec.c', 'src/client/identity.c', 'src/client/vault.c', 'src/client/read-model.c',
  'src/client/profile-store.c',
  include_directories: client_inc,
  dependencies: [gio, soup, jansson, sodium, secret], install: true)
install_headers('src/client/metiq-client.h', subdir: 'metiq')
import('pkgconfig').generate(client, requires: [gio, jansson])
client_dep = declare_dependency(link_with: client, include_directories: client_inc,
  dependencies: [gio, jansson, sodium])
vectors = executable('metiq-vectors', 'tests/vectors.c', dependencies: client_dep)
test('gateway-v4 vectors and codec', vectors, args: meson.project_source_root() / contract)
desktop_contract_test = executable('metiq-desktop-contract-test', 'tests/desktop-contract.c', include_directories: client_inc)
test('desktop feature tables', desktop_contract_test)

pixbuf = dependency('gdk-pixbuf-2.0')
pipewire = dependency('libpipewire-0.3', version: '>=0.3.44', required: false)
node_sources = files('node/metiq-node.c', 'node/metiq-portal-screenshot.c')
node_deps = [client_dep, pixbuf]
portal_test_args = []
if pipewire.found()
  node_sources += files('node/metiq-portal-capture.c', 'node/metiq-pipewire-frame.c')
  node_deps += [pipewire]
  portal_test_args += ['-DHAVE_PIPEWIRE']
  install_headers('node/metiq-portal-capture.h', subdir: 'metiq')
endif
node = library('metiq-node', node_sources,
  include_directories: include_directories('node'), dependencies: node_deps, install: true)
install_headers('node/metiq-node.h', subdir: 'metiq')
portal_test = executable('metiq-portal-screenshot-test', 'tests/portal-screenshot.c',
  include_directories: include_directories('node'), link_with: node,
  dependencies: [client_dep, pixbuf], c_args: portal_test_args)
test('native capture portals', portal_test)
worker = executable('metiq-conformance', 'tests/worker.c',
  include_directories: include_directories('node'), link_with: node,
  dependencies: [client_dep, dependency('gio-unix-2.0')])

gtk = dependency('gtk4', version: '>=4.14', required: get_option('desktop'))
adw = dependency('libadwaita-1', version: '>=1.5', required: get_option('desktop'))
desktop_glib = dependency('glib-2.0', version: '>=2.80', required: get_option('desktop'))
if get_option('relay_chat').enabled()
  subdir('src/relaychat')
endif

if gtk.found() and adw.found() and desktop_glib.found()
  subdir('src/app')
endif
