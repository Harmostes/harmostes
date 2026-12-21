namespace CsharpApp;

public class Program
{
    public static void Main(string[] args)
    {
        System.Console.WriteLine(new Service().LoadOrder("orders"));
    }
}
