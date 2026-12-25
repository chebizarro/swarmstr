#include "signer-identity.h"
#include <grotto-panels.h>

/* A read-only snapshot of Metiq's selection, not a Grotto management client.
 * Never carry a signer handle, profile slot, relay URI or permissions here. */
typedef struct {
    GObject parent;
    GListStore *identities;
} SignerIdentity;
typedef GObjectClass SignerIdentityClass;

static GListModel *get_model(GrottoPanelsService *service, GrottoPanelsModel model)
{
    SignerIdentity *self = (SignerIdentity *)service;
    return model == GROTTO_PANELS_IDENTITIES ? G_LIST_MODEL(self->identities) : NULL;
}

static gboolean is_available(GrottoPanelsService *service G_GNUC_UNUSED)
{
    return TRUE;
}

static void service_init(GrottoPanelsServiceInterface *iface)
{
    iface->get_model = get_model;
    iface->is_available = is_available;
}

G_DEFINE_FINAL_TYPE_WITH_CODE(SignerIdentity, signer_identity, G_TYPE_OBJECT,
    G_IMPLEMENT_INTERFACE(GROTTO_TYPE_PANELS_SERVICE, service_init))

static void dispose(GObject *object)
{
    g_clear_object(&((SignerIdentity *)object)->identities);
    G_OBJECT_CLASS(signer_identity_parent_class)->dispose(object);
}

static void signer_identity_class_init(SignerIdentityClass *klass)
{
    G_OBJECT_CLASS(klass)->dispose = dispose;
}

static void signer_identity_init(SignerIdentity *self)
{
    self->identities = g_list_store_new(GROTTO_TYPE_PANELS_ITEM);
}

GtkWidget *app_signer_identity_new(const char *npub)
{
    if (!npub || !g_str_has_prefix(npub, "npub1")) return NULL;
    GrottoPanelsMetadata metadata = {.id = npub, .public_key = npub, .state = "unknown"};
    /* Suppress Grotto's backup prompt: Metiq doesn't know the custody state. */
    g_autoptr(GrottoPanelsItem) item =
        grotto_panels_item_new_with_backup_banner_state(&metadata, TRUE, NULL);
    if (!item) return NULL;
    GrottoPanelsService *service = g_object_new(signer_identity_get_type(), NULL);
    g_list_store_append(((SignerIdentity *)service)->identities, item);
    GtkWidget *panel = grotto_identity_panel_new(service, npub);
    g_object_unref(service);
    return panel;
}
