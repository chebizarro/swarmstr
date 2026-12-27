app_ui = import('gnome').compile_resources('metiq-ui', '../../data/metiq.gresource.xml',
  source_dir: '../../data')
app_sources = files('controller.c', 'trust.c', 'desktop-snapshots.c')
management_sources = files('surfaces/management.c', 'surfaces/management-data.c', 'surfaces/tasks.c', 'surfaces/canvas.c', 'surfaces/memory.c', 'surfaces/memory-sync.c', 'surfaces/qr-texture.c')
capability_sources = files('surfaces/capabilities.c', 'surfaces/mcp-apps.c')
settings_sources = files('surfaces/settings.c')
service_pkg = get_option('service_package_binaries')
service_fs = import('fs')
service_cli_pin = service_pkg == '' ? '' : service_fs.hash(service_pkg / 'metiq', 'sha256')
service_daemon_pin = service_pkg == '' ? '' : service_fs.hash(service_pkg / 'metiqd', 'sha256')
service_config = configure_file(input: '../../../../internal/releasetrust/release-identity.json',
  output: 'helper-release-config.h', capture: true, command: [find_program('python3'), '-c', '''
import json, pathlib, sys
print('#define METIQ_RELEASE_IDENTITY', json.dumps(pathlib.Path(sys.argv[1]).read_text()))
print('#define METIQ_PACKAGE_CLI_PIN', json.dumps(sys.argv[2]))
print('#define METIQ_PACKAGE_DAEMON_PIN', json.dumps(sys.argv[3]))
''', '@INPUT@', service_cli_pin, service_daemon_pin])
service_libs = [client_dep, dependency('libcrypto'), dependency('libarchive')]
service_lib = static_library('metiq-service-controller', 'service-controller.c', 'helper-trust.c', service_config,
  dependencies: service_libs)
service_dep = declare_dependency(link_with: service_lib, dependencies: service_libs)
service_test = executable('metiq-service-controller-test', '../../tests/service-controller.c',
  include_directories: include_directories('.'), dependencies: service_dep)
test('Desktop local service controller', service_test,
  env: ['METIQ_SERVICE_FIXTURE=' + meson.project_source_root() / 'tests/service-release-fixture.py'])
voice_test = executable('metiq-voice-test', '../../tests/voice.c',
  include_directories: include_directories('.'), dependencies: [client_dep])
test('GTK Talk media', voice_test)
vte = dependency('vte-2.91-gtk4')
workspace_support = files('os-integration.c', 'desktop-entry.c', 'global-shortcut.c', 'onboarding.c', 'contexts.c', 'surfaces/connections.c', 'surfaces/workspace.c', 'surfaces/voice.c', 'surfaces/wake-word.c', 'audio.c', 'surfaces/review.c', 'surfaces/tenancy.c', 'surfaces/inbox-extras.c') + capability_sources + management_sources + settings_sources
workspace_sources = workspace_support + files('workspace.c')
qrencode = dependency('libqrencode')
zbar = dependency('zbar')
# Upstream sqlcipher.pc reports the SQLite baseline, not the cipher release.
sqlcipher = dependency('sqlcipher', method: 'pkg-config', required: false, allow_fallback: false)
use_system_cipher = false
if sqlcipher.found() and meson.can_run_host_binaries()
  probe = meson.get_compiler('c').run('''
    #include <sqlite3.h>
    #include <stdio.h>
    int main(void) {
      sqlite3 *db = NULL;
      sqlite3_stmt *stmt = NULL;
      int major = 0, minor = 0, patch = 0;
      int ok = sqlite3_libversion_number() >= 3051003 &&
        sqlite3_open(":memory:", &db) == SQLITE_OK &&
        sqlite3_prepare_v2(db, "PRAGMA cipher_version", -1, &stmt, NULL) == SQLITE_OK &&
        sqlite3_step(stmt) == SQLITE_ROW &&
        sscanf((const char *)sqlite3_column_text(stmt, 0), "%d.%d.%d", &major, &minor, &patch) == 3 &&
        (major > 4 || (major == 4 && (minor > 14 || (minor == 14 && patch >= 0))));
      sqlite3_finalize(stmt);
      sqlite3_close(db);
      return !ok;
    }
    ''', name: 'SQLCipher >=4.14.0 with SQLite >=3.51.3', dependencies: sqlcipher)
  use_system_cipher = probe.compiled() and probe.returncode() == 0
endif
if not use_system_cipher
  sqlcipher = subproject('sqlcipher').get_variable('sqlcipher_dep')
endif
store_sources = files('desktop-store.c', 'desktop-outbox.c', 'desktop-storage-lifecycle.c', 'desktop-pending-edits.c')
desktop_deps = [client_dep, service_dep, gtk, adw, sqlcipher, secret, qrencode, zbar, vte]
web_component_sources = files('webview-host.c', 'webview-bridge.c')
webkit = dependency('webkitgtk-6.0', required: get_option('web_component'))
desktop_args = []
gstreamer = dependency('gstreamer-app-1.0', required: get_option('talk_audio'))
talk_deps = []
talk_args = []
if gstreamer.found()
  talk_args += ['-DMETIQ_HAVE_GSTREAMER']
  talk_deps += [gstreamer]
endif
desktop_args += talk_args
gmodule = dependency('gmodule-2.0')
desktop_deps += talk_deps + [gmodule]
wake_option = get_option('wake_word').require(gstreamer.found(), error_message: 'Wake word requires Talk microphone capture')
wake_cmake = find_program('cmake', required: wake_option)
wake_option = wake_option.disable_auto_if(not wake_cmake.found())
if not wake_option.disabled()
  wake_pkg = subproject('metiq-wake', required: wake_option)
  if wake_pkg.found()
    desktop_args += ['-DMETIQ_WAKE_PACKAGE="' + wake_pkg.get_variable('kws_install') + '"']
  endif
endif
wake_test = executable('metiq-wake-test', '../../tests/wake-word.c', 'surfaces/wake-word.c', 'audio.c',
  include_directories: include_directories('.'), dependencies: [client_dep, gmodule])
test('GTK Wake word privacy lifecycle', wake_test)
if webkit.found()
  desktop_args += ['-DMETIQ_HAVE_WEBKIT']
  desktop_deps += [webkit]
endif
identity_sources = []
desktop_links = []
desktop_includes = []
if get_option('relay_chat').enabled()
  # The signer shares the adapter with provisional relay chat; no chat UI is enabled.
  panels_dep = subproject('grotto-panels').get_variable('panels_dep')
  desktop_links += [relay_chat]
  desktop_includes += [include_directories('../relaychat')]
  desktop_deps += chat_deps + [panels_dep]
  desktop_args += ['-DMETIQ_HAVE_SIGNER']
  identity_sources += files('signer-panel.c', 'signer-identity.c')
endif
if host_machine.system() == 'linux'
  indicator = dependency('ayatana-appindicator-glib', version: '>=2.0.3', required: false)
  if indicator.found()
    desktop_args += ['-DMETIQ_HAVE_INDICATOR']
    desktop_deps += [indicator]
  endif
  portal = dependency('libportal', required: false)
  if portal.found()
    desktop_args += ['-DMETIQ_HAVE_PORTAL']
    desktop_deps += [portal]
  endif
endif
desktop_app = executable('metiq-desktop', 'main.c', workspace_sources, web_component_sources, app_sources, store_sources, identity_sources, app_ui,
  dependencies: desktop_deps, link_whole: desktop_links, include_directories: desktop_includes,
  c_args: desktop_args, install: true)
install_data('../../../../docs/clients/SQLCipher-LICENSE',
  install_dir: get_option('datadir') / 'doc' / 'metiq-desktop')
configure_file(input: '../../data/org.metiq.Desktop.service.in', output: 'org.metiq.Desktop.service',
  configuration: {'metiq_desktop': get_option('prefix') / get_option('bindir') / 'metiq-desktop'},
  install_dir: get_option('datadir') / 'dbus-1/services')
install_data('../../data/org.metiq.Desktop.desktop', install_dir: get_option('datadir') / 'applications')
install_data('../../data/org.metiq.Desktop.svg', install_dir: get_option('datadir') / 'icons/hicolor/scalable/apps')

executable('metiq-gtk-smoke', 'main.c', workspace_sources, web_component_sources, app_sources, store_sources, app_ui,
  dependencies: [client_dep, service_dep, gtk, adw, qrencode, zbar, sqlcipher, secret, vte, gmodule] + talk_deps, c_args: ['-DMETIQ_SMOKE'] + talk_args)

controller_test = executable('metiq-controller-test', '../../tests/controller.c', app_sources, store_sources,
  include_directories: include_directories('.'), dependencies: [client_dep, sqlcipher, secret])
test('GTK desktop controller', controller_test)

workspace_test = executable('metiq-workspace-test', '../../tests/workspace.c', workspace_support, web_component_sources, app_sources, store_sources, app_ui,
  dependencies: [client_dep, service_dep, soup, gtk, adw, qrencode, zbar, sqlcipher, secret, vte, gmodule] + talk_deps, c_args: talk_args)
dbus_session = find_program('dbus-run-session', required: false)
xvfb = find_program('xvfb-run', required: false)
workspace_test_env = ['GTK_A11Y=test',
  'METIQ_DESKTOP_LINK_VECTORS=' + meson.project_source_root() / '../../docs/protocols/desktop-link-vectors.tsv',
  'METIQ_WSS_FIXTURES=' + meson.project_source_root() / contract / 'fixtures/wss']
if dbus_session.found()
  workspace_bus = meson.project_source_root() / 'tests/workspace-bus.conf'
  workspace_args = ['--config-file=' + workspace_bus, '--', workspace_test]
  if xvfb.found()
    # The Linux native CI lane runs Meson tests without an outer X server.
    test('GTK workspace', xvfb, args: ['-a', dbus_session.full_path()] + workspace_args, env: workspace_test_env)
  else
    test('GTK workspace', dbus_session, args: workspace_args, env: workspace_test_env)
  endif
else
  test('GTK workspace', workspace_test, env: workspace_test_env)
endif

memory_sync_test = executable('metiq-memory-sync-test', '../../tests/memory-sync.c',
  'surfaces/memory-sync.c', 'surfaces/qr-texture.c', app_sources, store_sources,
  dependencies: [client_dep, gtk, adw, qrencode, zbar, sqlcipher, secret])
if xvfb.found() and dbus_session.found()
  test('GTK memory sync pairing', xvfb, args: ['-a', dbus_session.full_path(), '--', memory_sync_test], env: ['GTK_A11Y=test'])
else
  test('GTK memory sync pairing', memory_sync_test)
endif

web_component_test = executable('metiq-web-component-test', '../../tests/web-component.c', 'surfaces/mcp-apps.c',
  web_component_sources, app_sources, store_sources,
  include_directories: include_directories('.'), dependencies: desktop_deps, c_args: desktop_args)
web_component_env = ['METIQ_WEB_BRIDGE_TRACES=' + meson.project_source_root() / contract / 'traces/desktop-w9.1']
if webkit.found() and xvfb.found() and dbus_session.found()
  test('Web component host', xvfb, args: ['-a', dbus_session.full_path(), '--', web_component_test], env: web_component_env)
else
  test('Web component host', web_component_test, env: web_component_env)
endif

if get_option('relay_chat').enabled()
  signer_panels_test = executable('metiq-signer-panels-test', '../../tests/signer-panels.c',
    'signer-identity.c', include_directories: include_directories('.'), dependencies: panels_dep)
  signer_panels_env = ['GTK_A11Y=test', 'G_DEBUG=fatal-warnings', 'GSETTINGS_BACKEND=memory']
  if xvfb.found() and dbus_session.found()
    test('Grotto static GType and GResource smoke', xvfb,
      args: ['-a', dbus_session.full_path(), '--', signer_panels_test], env: signer_panels_env)
  else
    test('Grotto static GType and GResource smoke', signer_panels_test, env: signer_panels_env)
  endif
  test('metiq-desktop static signer link', find_program('sh'),
    args: [files('../../tests/static-signer-link.sh'), desktop_app])
endif

if host_machine.system() == 'linux' and dbus_session.found() and find_program('gnome-keyring-daemon', required: false).found()
  store_test = executable('metiq-desktop-store-test', '../../tests/desktop-store.c', 'desktop-outbox.c', 'desktop-storage-lifecycle.c', 'desktop-pending-edits.c', app_sources,
    dependencies: [client_dep, sqlcipher, secret])
  sh = find_program('sh')
  isolated = files('../../tests/isolated-signer.sh')
  test('SQLCipher desktop store', sh,
    args: isolated + [dbus_session.full_path(), store_test, 'vault'])
  pending_review_args = isolated + [dbus_session.full_path(), workspace_test, 'workspace',
    '-p', '/workspace/PendingReviewAfterAutomaticReconnect']
  if xvfb.found()
    test('GTK pending review on reconnect', xvfb, args: ['-a', sh.full_path()] + pending_review_args, env: workspace_test_env)
  else
    test('GTK pending review on reconnect', sh, args: pending_review_args, env: workspace_test_env)
  endif
endif

management_test = executable('metiq-management-test', '../../tests/management.c', capability_sources, web_component_sources, management_sources, settings_sources, app_sources, store_sources,
  dependencies: [client_dep, gtk, adw, sqlcipher, secret, qrencode, zbar])
test('GTK management surfaces', management_test, env: [
  'METIQ_W11_TRACES=' + meson.project_source_root() / contract / 'traces/desktop-w1.1/current',
])
