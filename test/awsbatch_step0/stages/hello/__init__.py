import martian


def main(args, outs):
    martian.log_info("HELLO running for name=%s" % args.name)
    outs.greeting = "Hello, %s!" % args.name
