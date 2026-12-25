# Build adapter for the unmodified Grotto Panels widget sources at the wrap pin.
# The upstream standalone target is a DSO; Metiq needs only its widget archive,
# not the Control1 adapter, its tests, or the signer daemon.
project('grotto-panels', 'c', version: '0.1.2', license: 'MIT',
  default_options: ['c_std=c11'])
dir = 'gnome/grotto-panels'
gtk = dependency('gtk4', version: '>=4.14')
adw = dependency('libadwaita-1', version: '>=1.5')
intl = dependency('intl', required: false)
version = configuration_data({
  'GROTTO_PANELS_VERSION_MAJOR': 0, 'GROTTO_PANELS_VERSION_MINOR': 1,
  'GROTTO_PANELS_VERSION_MICRO': 2,
})
version.set_quoted('GROTTO_PANELS_VERSION', meson.project_version())
configure_file(output: 'grotto-panels-version.h', configuration: version)

resources = import('gnome').compile_resources('grotto-panels-resources',
  dir / 'data/grotto-panels.gresource.xml', source_dir: dir / 'data',
  export: false, c_name: 'grotto_panels_resources')
sources = [
  'grotto-app-info.c', 'grotto-identity-picker.c', 'grotto-apps-panel.c',
  'grotto-app-detail.c', 'grotto-activity-panel.c', 'grotto-remote-panel.c',
  'grotto-identity-panel.c', 'grotto-profile-view.c', 'grotto-panel.c',
  'grotto-panels-service.c', 'grotto-panels-validation.c',
]
panel_sources = []
foreach source : sources
  panel_sources += files(dir / 'src' / source)
endforeach
inc = include_directories(dir / 'include/grotto-panels-0', '.')
panels = static_library('grotto-panels-0', panel_sources, resources,
  include_directories: inc, dependencies: [gtk, adw, intl],
  gnu_symbol_visibility: 'hidden',
  c_args: ['-DGROTTO_PANELS_COMPILATION', '-DGETTEXT_PACKAGE="grotto-panels"',
    '-DGROTTO_PANELS_LOCALEDIR="@0@"'.format(get_option('prefix') / get_option('localedir')),
    '-DGDK_VERSION_MIN_REQUIRED=GDK_VERSION_4_14', '-DGDK_VERSION_MAX_ALLOWED=GDK_VERSION_4_14',
    '-DGTK_VERSION_MIN_REQUIRED=GTK_VERSION_4_14', '-DGTK_VERSION_MAX_ALLOWED=GTK_VERSION_4_14',
    '-DADW_VERSION_MIN_REQUIRED=ADW_VERSION_1_5', '-DADW_VERSION_MAX_ALLOWED=ADW_VERSION_1_5',
    '-Werror=deprecated-declarations'])
# The GResource object's constructor has no callers; retain it with the archive.
panels_dep = declare_dependency(link_whole: panels, include_directories: inc,
  dependencies: [gtk, adw, intl])
install_data(dir / 'LICENSE', rename: 'grotto-panels-LICENSE',
  install_dir: get_option('datadir') / 'doc/metiq-desktop')
install_data('LICENSE', rename: 'nostrc-LICENSE',
  install_dir: get_option('datadir') / 'doc/metiq-desktop')
