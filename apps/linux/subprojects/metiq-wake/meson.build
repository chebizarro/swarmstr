project('metiq-wake', 'c')
cmake = find_program('cmake')
sh = find_program('sh')
kws_stage = meson.current_build_dir() / 'package'
kws_install = get_option('prefix') / get_option('libexecdir') / 'metiq-wake'
kws_build = custom_target('stage wake word package',
  input: files('CMakeLists.txt', 'subproject-paths.cmake', 'spotter.c', 'spotter.h', 'smoke.c',
               'pronunciation.dict', 'LICENSE', 'MODEL-LICENSE'),
  output: 'package.stamp',
  command: [sh, files('stage.sh'), cmake, meson.current_source_dir(), meson.current_build_dir() / 'cmake',
            kws_stage, '@OUTPUT@'],
  build_by_default: true)
meson.add_install_script(sh, files('install.sh'), kws_stage, kws_install)
