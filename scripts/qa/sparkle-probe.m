// Process-lifecycle probe for the real Sparkle framework in a disposable bundle.
#import <AppKit/AppKit.h>
#import <Sparkle/Sparkle.h>
#import <unistd.h>

static void report(NSString *event)
{
    NSBundle *bundle = NSBundle.mainBundle;
    NSString *base = [bundle objectForInfoDictionaryKey:@"MetiqQAEventBase"];
    NSString *version = [bundle objectForInfoDictionaryKey:@"CFBundleVersion"];
    NSURL *url = [NSURL URLWithString:[NSString stringWithFormat:@"%@/%@/%@/%d", base, event, version, getpid()]];
    NSMutableURLRequest *request = [NSMutableURLRequest requestWithURL:url];
    [request setValue:bundle.bundleURL.absoluteString forHTTPHeaderField:@"X-Metiq-QA-Bundle"];
    [[[NSURLSession sharedSession] dataTaskWithRequest:request] resume];
}

@interface ProbeDriver : SPUStandardUserDriver
@end

@implementation ProbeDriver
- (void)showUserInitiatedUpdateCheckWithCancellation:(void (^)(void))cancel { (void)cancel; }
- (void)showUpdateFoundWithAppcastItem:(SUAppcastItem *)item state:(SPUUserUpdateState *)state reply:(void (^)(SPUUserUpdateChoice))reply
{
    (void)item; (void)state;
    report(@"found");
    reply(SPUUserUpdateChoiceInstall);
}
- (void)showDownloadInitiatedWithCancellation:(void (^)(void))cancel { (void)cancel; }
- (void)showDownloadDidReceiveExpectedContentLength:(uint64_t)length { (void)length; }
- (void)showDownloadDidReceiveDataOfLength:(uint64_t)length { (void)length; }
- (void)showDownloadDidStartExtractingUpdate { report(@"extracting"); }
- (void)showExtractionReceivedProgress:(double)progress { (void)progress; }
- (void)showReadyToInstallAndRelaunch:(void (^)(SPUUserUpdateChoice))reply { reply(SPUUserUpdateChoiceInstall); }
- (void)showInstallingUpdateWithApplicationTerminated:(BOOL)terminated retryTerminatingApplication:(void (^)(void))retry
{
    (void)terminated; (void)retry;
    report(@"installing");
}
- (void)showUpdaterError:(NSError *)error acknowledgement:(void (^)(void))acknowledge
{
    NSLog(@"Sparkle qualification: %@", error);
    report(@"error");
    acknowledge();
}
- (void)showUpdateNotFoundWithError:(NSError *)error acknowledgement:(void (^)(void))acknowledge
{
    [self showUpdaterError:error acknowledgement:acknowledge];
}
- (void)dismissUpdateInstallation {}
@end

@interface ProbeDelegate : NSObject <NSApplicationDelegate>
@property(nonatomic, strong) SPUUpdater *updater;
@end

@implementation ProbeDelegate
- (void)applicationDidFinishLaunching:(NSNotification *)notification
{
    (void)notification;
    report(@"launched");
    NSBundle *bundle = NSBundle.mainBundle;
    if ([[bundle objectForInfoDictionaryKey:@"CFBundleVersion"] isEqualToString:@"1.0.1"]) {
        ProbeDriver *driver = [[ProbeDriver alloc] initWithHostBundle:bundle delegate:nil];
        self.updater = [[SPUUpdater alloc] initWithHostBundle:bundle applicationBundle:bundle userDriver:driver delegate:nil];
        NSError *error = nil;
        if (![self.updater startUpdater:&error]) {
            NSLog(@"Sparkle could not start: %@", error);
            report(@"error");
            return;
        }
        [self.updater checkForUpdates];
    }
}
@end

int main(void)
{
    @autoreleasepool {
        NSString *home = [NSBundle.mainBundle objectForInfoDictionaryKey:@"MetiqQAHome"];
        if (home == nil) return 2;
        setenv("HOME", home.fileSystemRepresentation, 1);
        setenv("CFFIXED_USER_HOME", home.fileSystemRepresentation, 1);
        NSApplication *app = NSApplication.sharedApplication;
        [app setActivationPolicy:NSApplicationActivationPolicyAccessory];
        __attribute__((objc_precise_lifetime)) ProbeDelegate *delegate = [ProbeDelegate new];
        app.delegate = delegate;
        [app run];
    }
    return 0;
}
