use strict;
use warnings;
use PMG::API2::Subscription;
use PVE::INotify;

my $file = '/etc/proxcloud-app/secrets/subscriptionKey';
exit 0 if !-s $file;
open my $fh, '<', $file or die;
my $key = do { local $/; <$fh> };
chomp $key;
my $node = PVE::INotify::nodename();
my $api = 'PMG::API2::Subscription';
my $current = $api->get({ node => $node });

if (($current->{key} // '') ne $key) {
    # PMG writes a provisional record before contacting the subscription server.
    # Do not replace a working key or its APT credentials on a failed attempt.
    my $write = \&PMG::API2::Subscription::write_etc_subscription;
    no warnings 'redefine';
    local *PMG::API2::Subscription::write_etc_subscription = sub {
        $write->(@_) if $_[0]->{status} eq 'active';
    };
    $api->set({ node => $node, key => $key });
}
my $info = $api->get({ node => $node });
exit (($info->{key} // '') eq $key && $info->{status} eq 'active' ? 0 : 1);
