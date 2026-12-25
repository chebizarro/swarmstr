#pragma once
#include <adwaita.h>
#include "../controller.h"

GtkWidget *settings_page_new(void);
void pending_edit_close(GtkWidget *parent);
void pending_edit_prompt(GtkWidget *parent, AppController *);
void pending_edit_field(GtkWidget *box, AppController *, const char *task_id, const char *field, const char *label);
void settings_pending_changed(GtkWidget *page);
void settings_bind(GtkWidget *, AppController *, gboolean invalidated);

/* A fresh projection cannot promote a draft's base until review. */
typedef struct { json_t *base, *draft, *fresh; } SettingsDraft;
void settings_draft_receive(SettingsDraft *, const json_t *projection);
gboolean settings_draft_overlap(const SettingsDraft *, const char *path);
void settings_draft_review(SettingsDraft *, const json_t *choices);
void settings_draft_clear(SettingsDraft *);
