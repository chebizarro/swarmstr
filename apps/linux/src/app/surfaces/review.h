#pragma once
#include <adwaita.h>
#include "../controller.h"

GtkWidget *review_page_new(gboolean changes);
void review_page_bind(GtkWidget *, AppController *, guint64 epoch, const char *session, const char *endpoint);
GtkWidget *worktree_review_pane(void);
