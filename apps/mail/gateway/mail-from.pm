package ProxCloud::MailFrom;

use strict;
use warnings;
use parent 'Mail::SpamAssassin::Plugin';

sub new {
    my ($class, $main) = @_;
    my $self = $class->SUPER::new($main);
    $self->register_eval_rule('proxcloud_ambiguous_from');
    return $self;
}

# DKIM alignment of one author must not authorize an additional From author.
sub proxcloud_ambiguous_from {
    my ($self, $message) = @_;
    my @fields = $message->get('From:raw');
    my @authors = $message->get('From:addr');
    return @fields != 1 || @authors != 1;
}

1;
